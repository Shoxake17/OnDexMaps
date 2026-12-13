package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Marshrutlash — o'z-o'zimiz ko'targan OSRM'ga proksi.
//
// ┌─ NEGA ALOHIDA FAYL VA ALOHIDA HIMOYA QATLAMI ──────────────────────┐
// Bu — /v1/search, /v1/resolve, /v1/mahallas'dan TUBDAN farq qiladigan
// endpoint: bazaga emas, TASHQI (garchi bizniki bo'lsa ham) jarayonga
// tarmoq so'rovi yuboradi. Bu degani — yangi xato turlari (tarmoq
// uzilishi, sekin javob, noto'g'ri format) va yangi suiste'mol yo'li
// (qimmat hisoblashni takror so'rash). Shu sabab:
//   - alohida, qattiqroq rate-limit (`routeLimiter`, ratelimit.go)
//   - qat'iy vaqt chegarasi (`routeHTTPTimeout`)
//   - javob hajmi chegarasi (`io.LimitReader`)
//   - OSRM'ning xom javobi HECH QACHON mijozga forward qilinmaydi —
//     faqat kerakli maydonlar o'qib olinib, o'z shaklimizda qaytariladi
//
// └──────────────────────────────────────────────────────────────────┘
const (
	// routeHTTPTimeout — OSRM chindan sekinlashsa ham goroutine
	// abadiy osilib qolmasin.
	routeHTTPTimeout = 5 * time.Second

	// routeMaxResponseBytes — OSRM (yoki uni almashtirgan har qanday
	// buzuq/soxta javob) xotirani tugatmasin.
	//
	// 2 MiB dan 8 MiB ga oshirildi: chegara butun mamlakatga
	// kengaygach marshrut ham uzayadi (Nukus–Termiz ≈ 990 km), va
	// uning geometriyasi bitta shahar ichidagi yo'ldan ancha katta.
	routeMaxResponseBytes = 8 << 20
)

// ┌─ MARSHRUT HUDUDI — BUTUN O'ZBEKISTON ──────────────────────────────┐
// Bu chegara `routes_geo.go` dagi `minLat/minLng` DAN FARQLI va
// ataylab kengroq.
//
// O'sha tor chegara (40.5–41.6° N, 70.5–72.0° E) qidiruv va teskari
// geokodlash uchun to'g'ri: mahalla va ko'cha ma'lumotimiz hozircha
// Chust atrofida, undan tashqarida javob baribir bo'lmasdi.
//
// Marshrut esa BOSHQA manbadan keladi — o'z OSRM'imizdan, u
// `uzbekistan.osm.pbf` dan qurilgan va BUTUN mamlakatni qamraydi.
// 2026-09-28 da o'lchandi: Toshkent ichida, Chust→Toshkent,
// Buxoro→Toshkent, Nukus→Termiz va Xorazm→Farg'ona (1216 km) —
// hammasi `code: "Ok"` qaytardi.
//
// Ya'ni tor chegara marshrut uchun sun'iy to'siq edi: server
// ishlaydigan so'rovni rad etardi. Endi u xizmat ko'rsatadigan
// haqiqiy hududga — mamlakat chegarasiga — moslandi
// (`internal/places` dagi qiymatlar bilan bir xil).
// └────────────────────────────────────────────────────────────────────┘
const (
	routeMinLat, routeMaxLat = 37.0, 45.8
	routeMinLng, routeMaxLng = 55.5, 73.5
)

var routeHTTPClient = &http.Client{Timeout: routeHTTPTimeout}

func (s *Server) registerRouteRoutes(mux *http.ServeMux) {
	// ScopePublic: sayt anonim ishlaydi, xuddi boshqa geo
	// endpoint'lar kabi. Himoya — ALOHIDA qattiqroq rate-limit
	// (routeLimit), umumiy limiter emas.
	mux.HandleFunc("GET /v1/route", s.routeLimit(s.requireScope(ScopePublic, s.handleRoute)))
}

// osrmResponse — OSRM /route javobidan FAQAT bizga kerakli qism.
//
// Qolgan maydonlar (waypoints, alternative routes, legs ichidagi
// step-bosqichlar va h.k.) ATAYLAB o'qilmaydi: ular ishlatilmaydi va
// strukturaga qo'shilsa, kelajakda OSRM javobidagi har qanday
// o'zgarish bizning kontraktimizga tasodifan sizib kirishi mumkin edi.
type osrmResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Routes  []struct {
		DistanceM float64         `json:"distance"`
		DurationS float64         `json:"duration"`
		Geometry  json.RawMessage `json:"geometry"`
		// Legs — faqat `steps=true` so'ralganda o'qiladi (parseSteps),
		// xom holida hech qachon mijozga ketmaydi.
		Legs json.RawMessage `json:"legs"`
	} `json:"routes"`
}

// osrmLeg — OSRM leg ichidan FAQAT burilish ko'rsatmasi uchun kerakli maydonlar.
type osrmLeg struct {
	Steps []struct {
		Distance float64 `json:"distance"`
		Name     string  `json:"name"`
		Maneuver struct {
			Type     string    `json:"type"`
			Modifier string    `json:"modifier"`
			Exit     int       `json:"exit"`
			Location []float64 `json:"location"`
		} `json:"maneuver"`
	} `json:"steps"`
}

// RouteStep — burilish ko'rsatmasi (ovozli yo'l ko'rsatish uchun): OSRM
// manevri, u bajariladigan nuqta, keyingi manevrgacha masofa va ko'cha nomi.
type RouteStep struct {
	Type      string  `json:"type"`
	Modifier  string  `json:"modifier,omitempty"`
	Exit      int     `json:"exit,omitempty"`
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	DistanceM float64 `json:"distance_m"`
	Name      string  `json:"name,omitempty"`
}

// maxRouteSteps / maxStepNameRunes — javob hajmi chegaralari.
const (
	maxRouteSteps    = 500
	maxStepNameRunes = 80
)

// parseSteps — OSRM legs'dan burilish ko'rsatmalari. Buzuq yoki kutilmagan
// shakl marshrutni buzmaydi: ko'rsatmasiz (nil) qaytadi.
func parseSteps(raw json.RawMessage) []RouteStep {
	if len(raw) == 0 {
		return nil
	}
	var legs []osrmLeg
	if json.Unmarshal(raw, &legs) != nil {
		return nil
	}
	var out []RouteStep
	for _, leg := range legs {
		for _, st := range leg.Steps {
			loc := st.Maneuver.Location
			if len(loc) < 2 || st.Maneuver.Type == "" || len(out) >= maxRouteSteps {
				continue
			}
			name := []rune(strings.TrimSpace(st.Name))
			if len(name) > maxStepNameRunes {
				name = name[:maxStepNameRunes]
			}
			out = append(out, RouteStep{
				Type: st.Maneuver.Type, Modifier: st.Maneuver.Modifier, Exit: st.Maneuver.Exit,
				Lat: loc[1], Lng: loc[0], DistanceM: st.Distance, Name: string(name),
			})
		}
	}
	return out
}

// handleRoute — ikki nuqta orasidagi HAQIQIY yo'l bo'ylab marshrut.
//
// TARTIB: avval validatsiya (arzon), keyin xizmat mavjudligi, keyin
// tarmoq so'rovi (qimmat) — xuddi handleResolve'dagi kabi.
func (s *Server) handleRoute(w http.ResponseWriter, r *http.Request) {
	fromLat, okFromLat := parseCoord(r.URL.Query().Get("from_lat"), routeMinLat, routeMaxLat)
	fromLng, okFromLng := parseCoord(r.URL.Query().Get("from_lng"), routeMinLng, routeMaxLng)
	toLat, okToLat := parseCoord(r.URL.Query().Get("to_lat"), routeMinLat, routeMaxLat)
	toLng, okToLng := parseCoord(r.URL.Query().Get("to_lng"), routeMinLng, routeMaxLng)
	if !okFromLat || !okFromLng || !okToLat || !okToLng {
		httpError(w, http.StatusBadRequest, "from_lat/from_lng/to_lat/to_lng noto'g'ri yoki xizmat hududidan tashqarida")
		return
	}
	// Bir xil nuqta — mazmunsiz so'rov, OSRM'ga yuborishga arzimaydi.
	if fromLat == toLat && fromLng == toLng {
		httpError(w, http.StatusBadRequest, "boshlanish va tugash nuqtasi bir xil")
		return
	}

	if s.cfg.OSRMURL == "" {
		httpError(w, http.StatusServiceUnavailable, "marshrutlash xizmati sozlanmagan")
		return
	}

	// steps=true — burilish ko'rsatmalari ham (kuryer ilovasining ovozli
	// yo'l ko'rsatishi). Ixtiyoriy: sayt ularsiz ishlaydi, javob kichik qoladi.
	withSteps := r.URL.Query().Get("steps") == "true"
	route, err := s.fetchRoute(r.Context(), fromLat, fromLng, toLat, toLng, withSteps)
	if err != nil {
		if errors.Is(err, errNoRoute) {
			httpError(w, http.StatusNotFound, "bu ikki nuqta orasida yo'l topilmadi")
			return
		}
		// Haqiqiy sabab (tarmoq xatosi, OSRM manzili, timeout) FAQAT
		// logga — mijozga OSRM qayerda joylashganini bilish shart emas.
		slog.Error("marshrutlash xatosi", "err", err)
		httpError(w, http.StatusBadGateway, "marshrut hisoblanmadi")
		return
	}

	writeJSON(w, http.StatusOK, route)
}

var errNoRoute = errors.New("marshrut topilmadi")

// routeResult — mijozga qaytadigan, o'zimiz belgilagan shakl.
type routeResult struct {
	DistanceM float64         `json:"distance_m"`
	DurationS float64         `json:"duration_s"`
	Geometry  json.RawMessage `json:"geometry"`
	Steps     []RouteStep     `json:"steps,omitempty"`
}

func (s *Server) fetchRoute(ctx context.Context, fromLat, fromLng, toLat, toLng float64, withSteps bool) (*routeResult, error) {
	// Koordinatalar QAT'IY sonli qiymatlardan (parseCoord orqali
	// tekshirilgan) hosil bo'ladi — URL'ga foydalanuvchi matni
	// TO'G'RIDAN-TO'G'RI hech qachon qo'shilmaydi.
	coords := strconv.FormatFloat(fromLng, 'f', 6, 64) + "," + strconv.FormatFloat(fromLat, 'f', 6, 64) +
		";" + strconv.FormatFloat(toLng, 'f', 6, 64) + "," + strconv.FormatFloat(toLat, 'f', 6, 64)

	u := s.cfg.OSRMURL + "/route/v1/driving/" + coords + "?" + url.Values{
		"overview":     {"full"},
		"geometries":   {"geojson"},
		"alternatives": {"false"},
		"steps":        {strconv.FormatBool(withSteps)},
	}.Encode()

	ctx, cancel := context.WithTimeout(ctx, routeHTTPTimeout)
	defer cancel()

	//nolint:gosec // G704: SSRF emas — host qismi (`s.cfg.OSRMURL`)
	// operator konfiguratsiyasi (config.go), so'rovdan kelmaydi; yo'lga
	// qo'shiladigan yagona qism — yuqorida `strconv.FormatFloat` bilan
	// qat'iy sonli qiymatga aylantirilgan koordinatalar.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "OnDexMap/1.0 (+internal routing proxy)")

	//nolint:gosec // G704: yuqoridagi izohga qarang — `req` xavfsiz
	// qurilgan `u`dan yaratilgan.
	resp, err := routeHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, routeMaxResponseBytes))
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("osrm status " + strconv.Itoa(resp.StatusCode) + ": " + string(body))
	}

	var parsed osrmResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	if parsed.Code == "NoRoute" || parsed.Code == "NoSegment" {
		return nil, errNoRoute
	}
	if parsed.Code != "Ok" || len(parsed.Routes) == 0 {
		return nil, errors.New("osrm kutilmagan javob: code=" + parsed.Code + " msg=" + parsed.Message)
	}

	best := parsed.Routes[0]
	res := &routeResult{
		DistanceM: best.DistanceM,
		DurationS: best.DurationS,
		Geometry:  best.Geometry,
	}
	if withSteps {
		res.Steps = parseSteps(best.Legs)
	}
	return res, nil
}

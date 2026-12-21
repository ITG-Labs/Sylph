package subs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ITG-Labs/sylph/pkg/clientroute"
)

var browser = map[string]string{
	"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 Mobile Safari/604.1",
	"Accept":     "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
}

func browserGet(h http.Handler, host string, extra map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/"+testToken, nil)
	req.Host = host
	for k, v := range browser {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBrowserGetsAPage(t *testing.T) {
	core := &fakeCore{view: okView()}
	rec := browserGet(newTestServer(core, nil), "sub.example.com", map[string]string{"X-Forwarded-Proto": "https"})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("page = %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	link := "https://sub.example.com/" + testToken
	for _, want := range []string{
		"Sylph VPN", "Активна", ">95<", "Использовано 5 ГБ", "из 100 ГБ", "Оплачено до", "11 ноября 2026", "09:21 MSK",
		`href="happ://add/` + link + `"`, `href="v2raytun://import/` + link + `"`,
		"https://apps.apple.com/ru/app/happ-proxy-utility-plus/id6746188973", "https://play.google.com/store/apps/details?id=com.happproxy",
		"https://apps.apple.com/app/id6476628951", "https://play.google.com/store/apps/details?id=com.v2raytun.android",
		`value="` + link + `"`, `data-link="` + link + `"`, "Скопировать ссылку", "https://t.me/sylph_support",
		"Трафик по дням", `data-label="11 ноя."`, "512 МБ за день", "data:image/png;base64,",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "vless://") || strings.Contains(body, goldenConnections()[0].UUID) {
		t.Fatal("page leaks connections")
	}
	h := rec.Header()
	if h.Get("Referrer-Policy") != "no-referrer" || h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("X-Robots-Tag"), "noindex") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", h)
	}
	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe-inline") ||
		!strings.Contains(csp, "img-src data:") || !strings.Contains(csp, "font-src 'self'") {
		t.Fatalf("csp = %q", csp)
	}
	for _, tag := range []string{"script", "style"} {
		inline := between(t, body, "<"+tag+">", "</"+tag+">")
		sum := sha256.Sum256([]byte(inline))
		if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
			t.Fatalf("csp %q does not allow the inline %s", csp, tag)
		}
	}
	if len(core.calls) != 1 || core.calls[0].HWID != "" || !core.calls[0].Daily {
		t.Fatalf("browser must ask for daily traffic without taking a device slot: %+v", core.calls)
	}
}

func between(t *testing.T, s, open, close string) string {
	t.Helper()
	i := strings.Index(s, open)
	j := strings.Index(s, close)
	if i < 0 || j < i {
		t.Fatalf("no %s in page", open)
	}
	return s[i+len(open) : j]
}

func TestClientsStillGetProfiles(t *testing.T) {
	for name, hdr := range map[string]map[string]string{
		"mozilla without html":   {"User-Agent": "Mozilla/5.0", "Accept": "*/*"},
		"happ asking for html":   {"User-Agent": "Happ/1.6.0", "Accept": "text/html"},
		"forced format":          browser,
		"browser-like with hwid": {"User-Agent": browser["User-Agent"], "Accept": browser["Accept"], "X-Hwid": "hw-1"},
	} {
		t.Run(name, func(t *testing.T) {
			target := "/" + testToken
			if name == "forced format" {
				target += "?format=base64"
			}
			rec := get(newTestServer(&fakeCore{view: okView()}, nil), target, hdr)
			if rec.Code != http.StatusOK || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
				t.Fatalf("got %d %s", rec.Code, rec.Header().Get("Content-Type"))
			}
		})
	}
}

func TestIncyDetection(t *testing.T) {
	v := routingView(clientroute.Rule{Name: "route", Action: "proxy", Domain: []string{"domain:example.com"}})
	h := newTestServer(&fakeCore{view: v}, nil)
	body := get(h, "/"+testToken, nil).Body.String()
	for name, extra := range map[string]map[string]string{
		"agent":     {"User-Agent": "INCY/1/iOS"},
		"lowercase": {"User-Agent": "incy/2/Android"},
		"browser":   {"X-Client": "INCY"},
		"priority":  {"X-Client": "InCy", "User-Agent": "Happ/1"},
	} {
		t.Run(name, func(t *testing.T) {
			core := &fakeCore{view: v}
			rec := browserGet(newTestServer(core, nil), "sub.example.com", extra)
			if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
				!strings.HasPrefix(rec.Header().Get("Routing"), "incy://routing/onadd/") || rec.Body.String() != body {
				t.Fatalf("response: %d %s %.30s", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Routing"))
			}
			if len(core.calls) != 1 || core.calls[0].Daily || core.calls[0].SubToken != testToken {
				t.Fatalf("subscription requests: %+v", core.calls)
			}
		})
	}
	rec := browserGet(h, "sub.example.com", map[string]string{"X-Client": "INCYX"})
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || rec.Header().Get("Routing") != "" {
		t.Fatal("partial match overrode the page")
	}
}

func TestIncyAccessAndFormat(t *testing.T) {
	core := &fakeCore{view: okView()}
	h := newTestServer(core, nil)
	headers := map[string]string{"User-Agent": browser["User-Agent"], "Accept": "text/html", "X-Client": "INCY"}
	for path, code := range map[string]int{"/bad": 404, "/" + testToken + "?format=bad": 400} {
		if rec := get(h, path, headers); rec.Code != code {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	headers["X-Hwid"] = strings.Repeat("x", 257)
	if rec := get(h, "/"+testToken, headers); rec.Code != 400 || len(core.calls) != 0 {
		t.Fatalf("invalid requests: %d %+v", rec.Code, core.calls)
	}
	headers["X-Hwid"] = "hw-1"
	rec := get(h, "/"+testToken+"?format=clash", headers)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/yaml; charset=utf-8" || len(core.calls) != 1 || core.calls[0].HWID != "hw-1" {
		t.Fatalf("forced format: %d %+v", rec.Code, core.calls)
	}
	core.view.Status = StatusHWIDRequired
	if got := stubName(t, browserGet(h, "sub.example.com", map[string]string{"X-Client": "INCY"})); got != StubHWIDRequired {
		t.Fatalf("stub = %s", got)
	}
}

func TestTrafficGraphicsRespectCSP(t *testing.T) {
	v := okView()
	for _, tc := range []struct {
		used, limit int64
		want        string
	}{
		{0, 100 << 30, "0%"},
		{5 << 30, 100 << 30, "5%"},
		{125 << 30, 100 << 30, "100%"},
		{math.MaxInt64, math.MaxInt64, "100%"},
	} {
		v.TrafficUsedBytes = tc.used
		v.TrafficLimitBytes = &tc.limit
		body := browserGet(newTestServer(&fakeCore{view: v}, nil), "sub.example.com", nil).Body.String()
		if strings.Contains(body, ` style=`) {
			t.Error("page contains style attributes blocked by CSP")
		}
		meter := between(t, body, `class="meter"`, `<div class="labels`)
		if !strings.Contains(meter, `width="`+tc.want+`"`) {
			t.Errorf("used %d: missing %s in %s", tc.used, tc.want, meter)
		}
	}
}

func TestPageShowsQuotaLeftAfterOnePoolOverruns(t *testing.T) {
	var v View
	if err := json.Unmarshal([]byte(`{"status":"ok","traffic_limit_bytes":214748364800,"traffic_used_bytes":214748364800,"traffic_remaining_bytes":10737418240}`), &v); err != nil {
		t.Fatal(err)
	}
	body := browserGet(newTestServer(&fakeCore{view: &v}, nil), "sub.example.com", nil).Body.String()
	card := between(t, body, `class="card traffic"`, "</section>")
	for _, want := range []string{"<b>10</b>", `width="95%"`, "Использовано 190 ГБ", "из 200 ГБ"} {
		if !strings.Contains(card, want) {
			t.Errorf("missing %s in %s", want, card)
		}
	}
}

func TestDailySelectionUsesTheSameUnitsAsInitialRender(t *testing.T) {
	v := okView()
	v.Daily = []DayTraffic{{Day: "2026-11-11", Up: 1 << 20, Down: 768 << 10}}
	body := browserGet(newTestServer(&fakeCore{view: v}, nil), "sub.example.com", nil).Body.String()
	if !strings.Contains(body, `data-text="1 МБ за день"`) || !strings.Contains(body, `<span>1 МБ за день</span>`) {
		t.Fatal("selected day and initial detail must use the same whole megabytes")
	}
}

func TestPageOffersManualImportAndDownloads(t *testing.T) {
	body := browserGet(newTestServer(&fakeCore{view: okView()}, nil), "sub.example.com", nil).Body.String()
	apps := between(t, body, `<div class="apps">`, `</div>`+"\n"+`<details class="stores">`)
	for _, name := range []string{"SimpleXray", "ITG Ray"} {
		if !strings.Contains(apps, `>`+name+`</button>`) {
			t.Errorf("missing manual import button for %s", name)
		}
	}
	for _, repo := range []string{"SimpleXray", "ITG_Ray"} {
		if !strings.Contains(body, `href="https://github.com/IvanTopGaming/`+repo+`/releases"`) {
			t.Errorf("missing release link for %s", repo)
		}
	}
}

func TestTrafficBarsExposeDateAndUsage(t *testing.T) {
	body := browserGet(newTestServer(&fakeCore{view: okView()}, nil), "sub.example.com", nil).Body.String()
	for _, label := range []string{"9 ноя. · 1 ГБ", "10 ноя. · 1,5 ГБ", "11 ноя. · 512 МБ"} {
		if !strings.Contains(body, `aria-label="`+label+`"`) {
			t.Errorf("missing accessible traffic label %q", label)
		}
	}
}

func TestQRPreviewScalesWithItsContainer(t *testing.T) {
	body := browserGet(newTestServer(&fakeCore{view: okView()}, nil), "sub.example.com", nil).Body.String()
	preview := between(t, body, `class="qrbox"`, `</button>`)
	if !strings.Contains(preview, `<img `) || strings.Contains(preview, ` height="`) {
		t.Fatal("QR preview must use the square PNG's intrinsic aspect ratio at every width")
	}
}

func TestExpiredPageDoesNotAdvertiseUnlimitedTraffic(t *testing.T) {
	v := &View{Status: StatusExpired}
	body := browserGet(newTestServer(&fakeCore{view: v}, nil), "sub.example.com", nil).Body.String()
	if strings.Contains(body, "без лимита") || strings.Contains(body, "Использовано") || strings.Contains(body, "Оплачено до") {
		t.Error("expired subscription shows a current allowance")
	}
	if !strings.Contains(body, "Продли подписку") || !strings.Contains(body, "Скопировать ссылку") {
		t.Error("missing renewal guidance or subscription link")
	}
}

func TestPageExplainsTheStatus(t *testing.T) {
	for status, want := range map[string][]string{
		StatusExpired:         {"Подписка истекла", "Продли подписку"},
		StatusTrafficExceeded: {"Трафик исчерпан"},
		StatusHWIDRequired:    {"Активна", "HWID"},
		StatusDeviceLimit:     {"Лимит устройств"},
		StatusTrialUsed:       {"Пробный период использован"},
		"weird":               {"Доступ закрыт"},
	} {
		v := okView()
		v.Status = status
		rec := browserGet(newTestServer(&fakeCore{view: v}, nil), "sub.example.com", nil)
		for _, w := range want {
			if !strings.Contains(rec.Body.String(), w) {
				t.Fatalf("%s: page lacks %q", status, w)
			}
		}
	}
	v := okView()
	v.TrafficLimitBytes, v.ExpiresAt = nil, nil
	body := browserGet(newTestServer(&fakeCore{view: v}, nil), "sub.example.com", nil).Body.String()
	if !strings.Contains(body, "без лимита") || !strings.Contains(body, "Использовано 5 ГБ") || strings.Contains(body, "Оплачено до") {
		t.Fatalf("unlimited page:\n%s", body)
	}
	empty := okView()
	empty.Daily = nil
	if body := browserGet(newTestServer(&fakeCore{view: empty}, nil), "sub.example.com", nil).Body.String(); strings.Contains(body, "Трафик по дням") {
		t.Fatalf("history without daily data:\n%s", body)
	}
}

func TestPageWithAForgedHostHasNoClientButtons(t *testing.T) {
	rec := browserGet(newTestServer(&fakeCore{view: okView()}, nil), `evil.com"><script>alert(1)</script>`, nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "happ://") || strings.Contains(body, "alert(1)") || strings.Contains(body, "data:image/png;base64,") {
		t.Fatalf("forged host page:\n%s", body)
	}
	plain := browserGet(newTestServer(&fakeCore{view: okView()}, nil), "localhost:8080", nil).Body.String()
	if !strings.Contains(plain, `href="happ://add/http://localhost:8080/`+testToken+`"`) {
		t.Fatalf("plain http host:\n%s", plain)
	}
}

func TestQRCodeIsAPNG(t *testing.T) {
	raw := string(qrDataURL("https://sub.example.com/" + testToken))
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(raw, prefix) {
		t.Fatalf("qr = %.40q", raw)
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, prefix))
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	if b.Dx() != b.Dy() || b.Dx() < 200 {
		t.Fatalf("qr size = %v", b)
	}
	if qrDataURL("") != "" {
		t.Fatal("empty link must not produce a QR code")
	}
}

func TestFontAssetsAreServed(t *testing.T) {
	h := newTestServer(&fakeCore{}, nil)
	rec := get(h, "/assets/inter-latin.woff2", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" || rec.Body.Len() < 1000 {
		t.Fatalf("font = %d %s %d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers = %v", rec.Header())
	}
	license := get(h, "/assets/Inter-LICENSE", nil)
	if license.Code != http.StatusOK || !strings.HasPrefix(license.Header().Get("Content-Type"), "text/plain") ||
		!strings.Contains(license.Body.String(), "Copyright 2016 The Inter Project Authors") ||
		!strings.Contains(license.Body.String(), "SIL OPEN FONT LICENSE Version 1.1") {
		t.Fatal("missing Inter copyright or font license")
	}
	for _, bad := range []string{"/assets/nope.woff2", "/assets/other.txt"} {
		if rec := get(h, bad, nil); rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", bad, rec.Code)
		}
	}
}

func TestPageIsLoggedWithoutTheToken(t *testing.T) {
	var logs bytes.Buffer
	browserGet(newTestServer(&fakeCore{view: okView()}, &logs), "sub.example.com", nil)
	if !strings.Contains(logs.String(), `"format":"html"`) || strings.Contains(logs.String(), testToken) {
		t.Fatalf("logs = %s", logs.String())
	}
}

func TestTrialUsedStub(t *testing.T) {
	v := okView()
	v.Status = StatusTrialUsed
	rec := get(newTestServer(&fakeCore{view: v}, nil), "/"+testToken, map[string]string{"User-Agent": "Happ/1.6.0"})
	if got := stubName(t, rec); got != StubTrialUsed {
		t.Fatalf("stub = %q", got)
	}
}

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

type fakePairer struct {
	mu     sync.Mutex
	paired bool
	err    error
	phones []string
	before func() // runs inside PairPhone, before it answers
}

func (f *fakePairer) IsPaired() bool { return f.paired }

func (f *fakePairer) PairPhone(_ context.Context, phone string, push bool, ct whatsmeow.PairClientType, name string) (string, error) {
	f.mu.Lock()
	f.phones = append(f.phones, phone)
	f.mu.Unlock()
	if !push || ct != whatsmeow.PairClientChrome || name != "Chrome (Linux)" {
		return "", errors.New("wrong pairing arguments")
	}
	if f.before != nil {
		f.before()
	}
	return "ABCD-EFGH", f.err
}

const pcHost, pcOrigin = "wa.example.test", "https://wa.example.test"

// codePanel is an unpaired panel with a live QR cycle that started at clock.
func codePanel(t *testing.T, token string) (*panel, *fakePairer, *http.ServeMux, *time.Time) {
	t.Helper()
	clock := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	p, _, mux := testPanel(token, statusInfo{QR: []byte("png")})
	fp := &fakePairer{}
	p.pairer, p.now = fp, func() time.Time { return clock }
	p.pair.showQR([]byte("png"), func() {}, clock)
	return p, fp, mux, &clock
}

// post sends the code form like a browser; jar carries the paircode cookie between calls.
func post(mux *http.ServeMux, host, origin string, form url.Values, jar *string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/status/code", strings.NewReader(form.Encode()))
	r.Host, r.RemoteAddr = host, "198.51.100.7:4000"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if jar != nil && *jar != "" {
		r.AddCookie(&http.Cookie{Name: codeCookie, Value: *jar})
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == codeCookie && jar != nil {
			*jar = c.Value
		}
	}
	return w
}

func page(mux *http.ServeMux, jar string) string {
	r := httptest.NewRequest("GET", "/status", nil)
	r.Host = pcHost
	if jar != "" {
		r.AddCookie(&http.Cookie{Name: codeCookie, Value: jar})
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w.Body.String()
}

func flashOf(w *httptest.ResponseRecorder) string {
	loc, _ := url.Parse(w.Header().Get("Location"))
	return loc.Query().Get("m")
}

func TestPhoneDigits(t *testing.T) {
	for in, want := range map[string]string{
		"62 99999-9999":       "5562999999999",
		"(62) 9999-9999":      "556299999999",
		"062 99999 9999":      "5562999999999",
		"55 62 99999-9999":    "5562999999999",
		"+55 (62) 99999-9999": "5562999999999",
		"+1 415 555 0100":     "14155550100", // 11 digits, but the + says it is not Brazilian
		"0055 62 99999 9999":  "5562999999999",
		"1415 555 0100":       "5514155550100", // without + 11 digits are read as Brazilian
	} {
		if got, ok := phoneDigits(in); !ok || got != want {
			t.Errorf("phoneDigits(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "1234", "abc", "+0 999 9999", "1234567890123456"} {
		if got, ok := phoneDigits(bad); ok {
			t.Errorf("phoneDigits(%q) = %q accepted", bad, got)
		}
	}
	for in, want := range map[string]string{
		"5562999999999": "556299999999", "556299999999": "5562999999999",
		"556232999999": "", // landline: no ninth digit
		"14155550100":  "",
	} {
		if got := altNine(in); got != want {
			t.Errorf("altNine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPhoneCodeHappyPathAndBothForms(t *testing.T) {
	_, fp, mux, _ := codePanel(t, "secret-token")
	var jar string
	w := post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, &jar)
	if w.Code != http.StatusSeeOther || flashOf(w) != "" || jar == "" {
		t.Fatalf("request = %d %q cookie %q", w.Code, flashOf(w), jar)
	}
	if body := page(mux, jar); !strings.Contains(body, "ABCD-EFGH") || !strings.Contains(body, "terminado em 9999") ||
		!strings.Contains(body, "Conectar com número de telefone") || !strings.Contains(body, "Tentar sem o 9") {
		t.Fatalf("the requesting browser does not see its code:\n%s", body)
	}
	if w := post(mux, pcHost, pcOrigin, url.Values{"again": {"alt"}}, &jar); flashOf(w) != "" {
		t.Fatalf("alt form = %q", flashOf(w))
	}
	if got := strings.Join(fp.phones, ","); got != "5562999999999,556299999999" {
		t.Fatalf("PairPhone numbers = %s", got)
	}
	if body := page(mux, jar); !strings.Contains(body, "Tentar com o 9") {
		t.Fatal("after trying without the 9 the page should offer the form with it")
	}
}

func TestPhoneCodeOnlyForTheBrowserThatAsked(t *testing.T) {
	_, _, mux, _ := codePanel(t, "secret-token")
	var mine string
	post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, &mine)
	other := page(mux, "")
	if strings.Contains(other, "ABCD-EFGH") || strings.Contains(other, "terminado em") {
		t.Fatalf("a second browser sees the code or the number:\n%s", other)
	}
	if !strings.Contains(other, `name="phone"`) {
		t.Fatal("a second browser should get the form")
	}
	// A newer request from another browser replaces the code; the first browser is told.
	var theirs string
	post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 98888-7777"}}, &theirs)
	if body := page(mux, mine); strings.Contains(body, "ABCD-EFGH") || !strings.Contains(body, "não vale mais") {
		t.Fatalf("replaced code not announced:\n%s", body)
	}
}

func TestPhoneCodeGate(t *testing.T) {
	_, fp, mux, _ := codePanel(t, "secret-token")
	form := url.Values{"phone": {"62 99999-9999"}}
	for name, c := range map[string]struct {
		host, origin string
		want         int
	}{
		"other origin":   {pcHost, "https://evil.example", 403},
		"missing origin": {pcHost, "", 403},
	} {
		if w := post(mux, c.host, c.origin, form, nil); w.Code != c.want {
			t.Errorf("%s = %d, want %d", name, w.Code, c.want)
		}
	}
	r := httptest.NewRequest("GET", "/status/code", nil)
	r.Host = pcHost
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", w.Code)
	}
	big := url.Values{"phone": {strings.Repeat("9", panelMaxBody+1)}}
	if w := post(mux, pcHost, pcOrigin, big, nil); flashOf(w) != "pcnum" && w.Code < 400 {
		t.Errorf("oversized body = %d %q", w.Code, flashOf(w))
	}
	// No panel key: only a loopback Host, like the rest of the panel.
	_, fp2, open, _ := codePanel(t, "")
	if w := post(open, "wa.example.test", "http://wa.example.test", form, nil); w.Code != 403 {
		t.Errorf("no key, outside Host = %d, want 403", w.Code)
	}
	if w := post(open, "localhost:8080", "http://localhost:8080", form, nil); w.Code != http.StatusSeeOther || flashOf(w) != "" {
		t.Errorf("no key, loopback = %d %q", w.Code, flashOf(w))
	}
	if len(fp.phones) != 0 || len(fp2.phones) != 1 {
		t.Fatalf("refused requests reached WhatsApp: %v %v", fp.phones, fp2.phones)
	}
}

func TestPhoneCodeRefusals(t *testing.T) {
	p, fp, mux, _ := codePanel(t, "secret-token")
	if w := post(mux, pcHost, pcOrigin, url.Values{"phone": {"123"}}, nil); flashOf(w) != "pcnum" {
		t.Errorf("bad number = %q", flashOf(w))
	}
	if w := post(mux, pcHost, pcOrigin, url.Values{"again": {"same"}}, nil); flashOf(w) != "pcnum" {
		t.Errorf("again without an earlier request = %q", flashOf(w))
	}
	fp.err = errors.New("info query returned status 400: bad-request 5562999999999")
	var jar string
	if w := post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, &jar); flashOf(w) != "pcfail" {
		t.Errorf("WhatsApp error = %q", flashOf(w))
	}
	if body := page(mux, jar); strings.Contains(body, "5562999999999") || !strings.Contains(body, "Tentar o mesmo número sem o 9") {
		t.Errorf("after an error the page should offer the other form, without the number:\n%s", body)
	}
	fp.err, fp.paired = nil, true
	if w := post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, nil); flashOf(w) != "pcpaired" {
		t.Errorf("already paired = %q", flashOf(w))
	}
	p.info = func() statusInfo { return statusInfo{Paired: true} }
	if strings.Contains(page(mux, ""), `action="/status/code"`) {
		t.Error("a paired bridge still shows the code form")
	}
	if len(fp.phones) != 1 {
		t.Fatalf("PairPhone calls = %v", fp.phones)
	}
}

func TestPhoneCodeRateLimit(t *testing.T) {
	p, fp, mux, clock := codePanel(t, "secret-token")
	form := url.Values{"phone": {"62 99999-9999"}}
	for i := range codePerClient {
		if w := post(mux, pcHost, pcOrigin, form, nil); flashOf(w) != "" {
			t.Fatalf("request %d = %q", i, flashOf(w))
		}
	}
	if w := post(mux, pcHost, pcOrigin, form, nil); flashOf(w) != "pcwait" {
		t.Fatalf("past the per-client cap = %q", flashOf(w))
	}
	// Other addresses still get codes until the global cap; then everybody waits, but not for long.
	other := func(addr string) string {
		r := httptest.NewRequest("POST", "/status/code", strings.NewReader(form.Encode()))
		r.Host, r.RemoteAddr = pcHost, addr
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", pcOrigin)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return flashOf(w)
	}
	for i := codePerClient; i < codePerWindow; i++ {
		if got := other(fmt.Sprintf("203.0.113.%d:1", i)); got != "" {
			t.Fatalf("other client %d = %q", i, got)
		}
	}
	if got := other("192.0.2.1:1"); got != "pcwait" {
		t.Fatalf("past the global cap = %q", got)
	}
	*clock = clock.Add(codeWindow)
	p.pair.showQR([]byte("png"), func() {}, *clock) // still the same cycle object; give it time left
	p.pair.mu.Lock()
	p.pair.end = clock.Add(qrCycle)
	p.pair.mu.Unlock()
	if got := other("192.0.2.1:1"); got != "" {
		t.Fatalf("after the window = %q", got)
	}
	if len(fp.phones) != codePerWindow+1 {
		t.Fatalf("PairPhone calls = %d", len(fp.phones))
	}
}

func TestPhoneCodeCycleEnd(t *testing.T) {
	p, fp, mux, clock := codePanel(t, "secret-token")
	var jar string
	post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, &jar)
	p.pair.endCycle(false)
	if png, gap := p.pair.qr(); png != nil || !gap {
		t.Fatalf("after the cycle: png %v gap %v", png != nil, gap)
	}
	if body := page(mux, jar); strings.Contains(body, "ABCD-EFGH") || !strings.Contains(body, "não vale mais") {
		t.Fatalf("a dead code is still shown or not announced:\n%s", body)
	}

	// Asking again between cycles wakes the pairing loop; the code comes from the new cycle.
	loop := func() {
		select {
		case <-p.pair.wake:
			p.pair.showQR([]byte("png2"), func() {}, *clock)
		case <-time.After(5 * time.Second):
		}
	}
	go loop()
	if w := post(mux, pcHost, pcOrigin, url.Values{"again": {"same"}}, &jar); flashOf(w) != "" {
		t.Fatalf("request between cycles = %q", flashOf(w))
	}
	if body := page(mux, jar); !strings.Contains(body, "ABCD-EFGH") || !strings.Contains(body, `data-s="160"`) {
		t.Fatalf("new cycle code not shown with its full time:\n%s", body)
	}

	// Little time left: the running cycle is cancelled and the code comes from the next one.
	*clock = clock.Add(qrCycle - codeMinLeft + time.Second)
	cancelled := make(chan struct{})
	p.pair.mu.Lock()
	p.pair.cancel = func() { // what pairLoop does: the cycle ends, then the next starts only when woken
		close(cancelled)
		go func() {
			p.pair.endCycle(false)
			select {
			case <-p.pair.wake:
				p.pair.showQR([]byte("png3"), func() {}, *clock)
			case <-time.After(qrGap):
			}
		}()
	}
	cycle := p.pair.cycle
	p.pair.mu.Unlock()
	fp.before = func() {
		select {
		case <-cancelled:
		default:
			t.Error("PairPhone ran before the low-time cycle was replaced")
		}
	}
	if w := post(mux, pcHost, pcOrigin, url.Values{"again": {"same"}}, &jar); flashOf(w) != "" {
		t.Fatalf("request late in a cycle = %q", flashOf(w))
	}
	if p.pair.cycle != cycle+1 || !strings.Contains(page(mux, jar), `data-s="160"`) {
		t.Fatal("the code was not issued in a fresh cycle")
	}

	// The cycle ends while WhatsApp answers: the code is reported dead, never shown as live.
	fp.before = func() { p.pair.endCycle(false) }
	p.pair.sent = nil // past the per-client cap by now
	post(mux, pcHost, pcOrigin, url.Values{"again": {"same"}}, &jar)
	if body := page(mux, jar); strings.Contains(body, "ABCD-EFGH") {
		t.Fatal("a code from a cycle that ended mid-request is shown")
	}
}

func TestPairingSuccessClearsCode(t *testing.T) {
	p, _, mux, _ := codePanel(t, "secret-token")
	var jar string
	post(mux, pcHost, pcOrigin, url.Values{"phone": {"62 99999-9999"}}, &jar)
	p.pair.endCycle(true)
	if p.pair.cur != nil || p.pair.gap {
		t.Fatal("pairing left a code or a gap behind")
	}
}

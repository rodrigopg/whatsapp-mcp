package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestStatusIsTheHomePage(t *testing.T) {
	mux := http.NewServeMux()
	registerHomeRedirects(mux)
	mux.HandleFunc("/api/chats", func(w http.ResponseWriter, r *http.Request) {})
	h := apiGuard("tok", nil, mux)

	get := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	for _, p := range []string{"/", "/qr", "/qr?x=1", "/?next=//evil.example"} {
		rec := get(http.MethodGet, p)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/status" {
			t.Errorf("GET %s = %d %q, want 302 /status", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := get(http.MethodHead, "/"); rec.Code != http.StatusFound {
		t.Errorf("HEAD / = %d, want 302", rec.Code)
	}
	for _, p := range []string{"/qr.png", "/nope", "/qr/", "/status-x"} {
		if rec := get(http.MethodGet, p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
		}
	}
	if rec := get(http.MethodGet, "/api/chats"); rec.Code != http.StatusUnauthorized {
		t.Errorf("/api/chats without token = %d, want 401", rec.Code)
	}
}

func TestPanelEmbedsQRWithoutFile(t *testing.T) {
	t.Chdir(t.TempDir())
	os.Mkdir("store", 0o700)
	w := httptest.NewRecorder()
	newPanel("tok", "", func() statusInfo { return statusInfo{QR: []byte("\x89PNG")} }, nil).page(w, httptest.NewRequest("GET", "/status", nil))
	if b := w.Body.String(); !strings.Contains(b, `<img src="data:image/png;base64,iVBORw==" `) || strings.Contains(b, "/qr.png") {
		t.Errorf("panel does not embed the QR: %s", b)
	}
	if entries, _ := os.ReadDir("store"); len(entries) != 0 {
		t.Errorf("store/ has %d files, want none", len(entries))
	}
}

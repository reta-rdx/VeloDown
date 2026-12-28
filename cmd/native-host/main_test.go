package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

func serverPort(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPingDesktopIdentityCheck(t *testing.T) {
	// Fake 200 server must be rejected
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"app":"OtherApp","running":true}`))
	}))
	defer fakeSrv.Close()
	if pingDesktop(serverPort(t, fakeSrv)) {
		t.Fatal("expected non-VeloDown 200 server to fail pingDesktop")
	}

	// Plain HTML 200 server must be rejected
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html>ok</html>"))
	}))
	defer htmlSrv.Close()
	if pingDesktop(serverPort(t, htmlSrv)) {
		t.Fatal("expected plain HTML 200 server to fail pingDesktop")
	}

	// Genuine VeloDown ping must succeed
	realSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ping" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"app":"VeloDown","version":"1.0.0","running":true}`))
	}))
	defer realSrv.Close()
	if !pingDesktop(serverPort(t, realSrv)) {
		t.Fatal("expected genuine VeloDown ping server to pass pingDesktop")
	}
}

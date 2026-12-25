package sandbox

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPageStatus(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a redirect led to another server")
	}))
	defer elsewhere.Close()
	mux := http.NewServeMux()
	redirect := func(from, to string) {
		mux.HandleFunc(from, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) })
	}
	mux.HandleFunc("/ok", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/broken", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) })
	mux.HandleFunc("/hangup", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	redirect("/login", "/broken")
	redirect("/public", elsewhere.URL+"/ok")
	redirect("/same", elsewhere.URL+"/same")
	redirect("/a", "/b")
	redirect("/b", "/a")
	app := httptest.NewServer(mux)
	defer app.Close()

	for page, want := range map[string]int{
		"/ok": 200, "/broken": 500, "/login": 500, "/public": 200, "/same": 302, "/a": 302, "/missing": 404, "/hangup": 0,
	} {
		if got := pageStatus(app.URL + page); got != want {
			t.Errorf("%s: got %d, want %d", page, got, want)
		}
	}
	got := pageStatuses([]string{app.URL + "/ok", app.URL + "/hangup", "https" + app.URL[len("http"):] + "/ok"})
	if len(got) != 1 || got[app.URL+"/ok"] != 200 {
		t.Errorf("got %v", got)
	}
}

package canvas

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListAccountsFollowsPagesWithoutAnAccountID(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/accounts" || r.Header.Get("Authorization") != "Bearer admin-token" {
			t.Error("unexpected request", r.URL.Path)
		}
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"id":7,"name":"Sub","parent_account_id":1}]`))
			return
		}
		w.Header().Set("Link", `</api/v1/accounts?page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":1,"name":"Root","parent_account_id":null}]`))
	}))
	defer s.Close()
	got, err := ListAccounts(context.Background(), s.URL, "admin-token", s.Client().Transport)
	if err != nil || len(got) != 2 || got[0] != (Account{ID: "1", Name: "Root"}) || got[1] != (Account{ID: "7", Name: "Sub", ParentID: "1"}) {
		t.Fatal(got, err)
	}
}

func TestListAccountsRefusal(t *testing.T) {
	for name, reply := range map[string]func(http.ResponseWriter){
		"unauthorized": func(w http.ResponseWriter) { w.WriteHeader(401) },
		"forbidden":    func(w http.ResponseWriter) { w.WriteHeader(403) },
		"not an admin": func(w http.ResponseWriter) { _, _ = w.Write([]byte(`[]`)) },
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reply(w) }))
			defer s.Close()
			if _, err := ListAccounts(context.Background(), s.URL, "t", s.Client().Transport); !errors.Is(err, ErrAccountsRefused) {
				t.Fatal(err)
			}
		})
	}
	if _, err := ListAccounts(context.Background(), "http://canvas", "t", nil); err == nil {
		t.Fatal("plain http accepted")
	}
}

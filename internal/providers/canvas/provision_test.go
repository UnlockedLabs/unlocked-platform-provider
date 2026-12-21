package canvas

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProvisionReconcilesLostResponseAndBindsSSO(t *testing.T) {
	identity := "12345678-1234-1234-1234-123456789abc"
	created := false
	writes := 0
	lose := true
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("missing authorization")
		}
		if r.Method == "POST" {
			if r.URL.Path != "/api/v1/accounts/1/users" {
				t.Error(r.URL.Path)
			}
			_ = r.ParseForm()
			for k, v := range map[string]string{"pseudonym[sis_user_id]": "unlocked:" + identity, "pseudonym[authentication_provider_id]": "3", "pseudonym[unique_id]": "resident1", "pseudonym[send_confirmation]": "false"} {
				if r.Form.Get(k) != v {
					t.Errorf("incorrect %s", k)
				}
			}
			if r.Form.Get("pseudonym[password]") != "" {
				t.Error("new password created")
			}
			created = true
			writes++
			if lose {
				lose = false
				w.WriteHeader(502)
				return
			}
		}
		if r.URL.Path == "/api/v1/accounts/1" {
			_, _ = fmt.Fprint(w, `{"id":1,"root_account_id":null}`)
			return
		}
		if r.URL.Path == "/api/v1/users/22/logins" {
			_, _ = fmt.Fprint(w, `[{"id":33,"account_id":1,"unique_id":"resident1","authentication_provider_id":3}]`)
			return
		}
		if !created {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 22, "sis_user_id": "unlocked:" + identity})
	}))
	defer server.Close()
	client, e := NewClient(server.URL, "fixture-key", "1", server.Client().Transport)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = client.Provision(context.Background(), identity, "Test Resident", "resident1", "3"); e == nil {
		t.Fatal("lost response treated as success")
	}
	for i := 0; i < 2; i++ {
		row, e := client.Provision(context.Background(), identity, "Test Resident", "resident1", "3")
		if e != nil || row.ID != "22" || row.LoginID != "33" {
			t.Fatal(row, e)
		}
	}
	if writes != 1 {
		t.Fatal("duplicate account created", writes)
	}
}
func TestProvisionRejectsUnverifiedIdentityAndInvalidSSO(t *testing.T) {
	writes := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			writes++
		}
		_, _ = fmt.Fprint(w, `{"id":22,"sis_user_id":"somebody-else"}`)
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, "key", "1", server.Client().Transport)
	for _, auth := range []string{"", "openid_connect", "3"} {
		if _, e := client.Provision(context.Background(), "12345678-1234-1234-1234-123456789abc", "Resident", "resident1", auth); e == nil {
			t.Fatal("unverified identity accepted")
		}
	}
	if writes != 0 {
		t.Fatal("unsafe provisioning wrote data")
	}
}
func TestEnrollReconcilesLostResponseAndDoesNotResume(t *testing.T) {
	state := ""
	writes := 0
	lose := true
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/1/courses" {
			_, _ = fmt.Fprint(w, `[{"id":5,"name":"Approved fixture","workflow_state":"available"}]`)
			return
		}
		if r.URL.Path == "/api/v1/courses/5/settings" {
			_, _ = fmt.Fprint(w, `{"allow_student_organized_groups":false}`)
			return
		}
		if r.Method == "POST" {
			_ = r.ParseForm()
			if r.Form.Get("enrollment[user_id]") != "22" || r.Form.Get("enrollment[type]") != "StudentEnrollment" || r.Form.Get("enrollment[enrollment_state]") != "active" {
				t.Error("wrong enrollment")
			}
			state = "active"
			writes++
			if lose {
				lose = false
				w.WriteHeader(502)
				return
			}
		}
		if state == "" {
			_, _ = fmt.Fprint(w, "[]")
			return
		}
		_, _ = fmt.Fprintf(w, `[{"id":44,"course_id":5,"user_id":22,"type":"StudentEnrollment","enrollment_state":%q}]`, state)
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, "key", "1", server.Client().Transport)
	if _, e := client.EnrollResident(context.Background(), "5", "22", ""); e == nil {
		t.Fatal("lost response accepted")
	}
	if row, e := client.EnrollResident(context.Background(), "5", "22", ""); e != nil || row.ID != "44" {
		t.Fatal(row, e)
	}
	state = "inactive"
	if _, e := client.EnrollResident(context.Background(), "5", "22", ""); e == nil {
		t.Fatal("suspended enrollment implicitly resumed")
	}
	if writes != 1 {
		t.Fatal("duplicate enrollment", writes)
	}
	if _, e := client.EnrollResident(context.Background(), "6", "22", ""); e == nil {
		t.Fatal("course from another account accepted")
	}
}

// TestProvisionMovesALoginToTheSignInProvider covers a resident whose login
// was made for the OpenID Connect provider SAML replaced: it's moved to the
// SAML provider and read back, not refused. The platform is on sub-account
// 4, so the login is found and moved on root account 1.
func TestProvisionMovesALoginToTheSignInProvider(t *testing.T) {
	provider := "3"
	moves := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts/4":
			_, _ = fmt.Fprint(w, `{"id":4,"root_account_id":1}`)
		case r.URL.Path == "/api/v1/users/sis_user_id:unlocked:12345678-1234-1234-1234-123456789abc":
			_, _ = fmt.Fprint(w, `{"id":22,"sis_user_id":"unlocked:12345678-1234-1234-1234-123456789abc"}`)
		case r.URL.Path == "/api/v1/users/22/logins":
			_, _ = fmt.Fprintf(w, `[{"id":30,"account_id":1,"unique_id":"resident1","authentication_provider_id":%s}]`, provider)
		case r.Method == "PUT" && r.URL.Path == "/api/v1/accounts/1/logins/30":
			_ = r.ParseForm()
			provider = r.PostForm.Get("login[authentication_provider_id]")
			moves++
			_, _ = fmt.Fprintf(w, `{"id":30,"account_id":1,"unique_id":"resident1","authentication_provider_id":%s}`, provider)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, "key", "4", server.Client().Transport)
	user, err := client.Provision(context.Background(), "12345678-1234-1234-1234-123456789abc", "Resident", "resident1", "9")
	if err != nil || user.ID != "22" || user.LoginID != "30" || provider != "9" || moves != 1 {
		t.Fatal(user, err, provider, moves)
	}
	if _, err := client.Provision(context.Background(), "12345678-1234-1234-1234-123456789abc", "Resident", "resident1", "9"); err != nil || moves != 1 {
		t.Fatal("moved again", err, moves)
	}
}

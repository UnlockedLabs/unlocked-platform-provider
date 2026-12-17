package canvas

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// TestLinkableAccount checks staff can link only a user with one login in
// the account who is no admin and has no enrollment but a student's.
func TestLinkableAccount(t *testing.T) {
	logins := map[string]string{
		"22": `[{"id":30,"account_id":1,"unique_id":"vendor1"},{"id":31,"account_id":2,"unique_id":"elsewhere"}]`,
		"23": `[{"id":32,"account_id":1,"unique_id":"a"},{"id":33,"account_id":1,"unique_id":"b"}]`,
		"24": `[{"id":34,"account_id":1,"unique_id":"teacher"}]`,
		"25": `[{"id":35,"account_id":1,"unique_id":"admin"}]`,
	}
	enrollments := map[string]string{"22": "StudentEnrollment", "24": "TeacherEnrollment", "25": "StudentEnrollment"}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/1/admins" {
			if r.URL.Query().Get("user_id[]") == "25" {
				_, _ = fmt.Fprint(w, `[{"id":1}]`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/users/"), "/")
		switch {
		case len(parts) == 2 && parts[1] == "logins" && logins[parts[0]] != "":
			_, _ = fmt.Fprint(w, logins[parts[0]])
		case len(parts) == 2 && parts[1] == "enrollments" && enrollments[parts[0]] != "":
			_, _ = fmt.Fprintf(w, `[{"user_id":%s,"type":"StudentEnrollment"},{"user_id":%s,"type":%q}]`, parts[0], parts[0], enrollments[parts[0]])
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, "key", "1", server.Client().Transport)
	ctx := context.Background()
	got, err := client.linkableAccount(ctx, "22")
	if err != nil || got.LoginID != "30" || got.LoginName != "vendor1" {
		t.Fatal(got, err)
	}
	if _, err := client.linkableAccount(ctx, "23"); !errors.Is(err, providers.ErrAccountNotLinkable) {
		t.Fatal("two logins accepted", err)
	}
	if _, err := client.linkableAccount(ctx, "24"); !errors.Is(err, providers.ErrStaffEnrollment) {
		t.Fatal("teacher accepted", err)
	}
	if _, err := client.linkableAccount(ctx, "25"); !errors.Is(err, providers.ErrStaffEnrollment) {
		t.Fatal("admin accepted", err)
	}
	if _, err := client.linkableAccount(ctx, "../1"); err == nil {
		t.Fatal("invalid user accepted")
	}
}

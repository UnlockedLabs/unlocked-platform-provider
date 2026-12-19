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
// the account who is no admin and has no enrollment but a student's. The
// platform is on sub-account 4, so the logins are on root account 1, and an
// admin of either account is staff.
func TestLinkableAccount(t *testing.T) {
	logins := map[string]string{
		"22": `[{"id":30,"account_id":1,"unique_id":"vendor1"},{"id":31,"account_id":2,"unique_id":"elsewhere"}]`,
		"23": `[{"id":32,"account_id":1,"unique_id":"a"},{"id":33,"account_id":1,"unique_id":"b"}]`,
		"24": `[{"id":34,"account_id":1,"unique_id":"teacher"}]`,
		"25": `[{"id":35,"account_id":1,"unique_id":"admin"}]`,
		"26": `[{"id":36,"account_id":1,"unique_id":"rootadmin"}]`,
	}
	enrollments := map[string]string{"22": "StudentEnrollment", "24": "TeacherEnrollment", "25": "StudentEnrollment", "26": "StudentEnrollment"}
	admins := map[string]string{"/api/v1/accounts/4/admins": "25", "/api/v1/accounts/1/admins": "26"}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/4" {
			_, _ = fmt.Fprint(w, `{"id":4,"root_account_id":1}`)
			return
		}
		if admin, ok := admins[r.URL.Path]; ok {
			if r.URL.Query().Get("user_id[]") == admin {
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
	client, _ := NewClient(server.URL, "key", "4", server.Client().Transport)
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
	if _, err := client.linkableAccount(ctx, "26"); !errors.Is(err, providers.ErrStaffEnrollment) {
		t.Fatal("root account admin accepted", err)
	}
	if _, err := client.linkableAccount(ctx, "../1"); err == nil {
		t.Fatal("invalid user accepted")
	}
}

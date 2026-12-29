package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// adoptingPlatform is like Kolibri: it removes suspended enrollments, and uses
// an account Provider Platforms linked only once it has taken it over.
type adoptingPlatform struct {
	removingPlatform
	// owners is each old account's Identifier and username.
	owners  map[string][2]string
	adopted map[string]bool
}

func (l adoptingPlatform) AdoptStudent(_ context.Context, stored string, r providers.StudentRequest) (providers.ProvisionedUser, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := strings.ToLower(strings.ReplaceAll(stored, "-", ""))
	if l.owners[id] != [2]string{r.UserNumber, r.Username} {
		return providers.ProvisionedUser{}, providers.ErrAccountNotResidents
	}
	l.adopted[id] = true
	return providers.ProvisionedUser{ID: id}, nil
}

func (l adoptingPlatform) usable(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, old := l.owners[id]; old && !l.adopted[id] {
		return errors.New("the account isn't one UnlockEd took over")
	}
	if strings.Contains(id, "-") {
		return errors.New("invalid Kolibri ID")
	}
	return nil
}

func (l adoptingPlatform) CreateEnrollment(ctx context.Context, r providers.EnrollmentRequest) (providers.Enrollment, error) {
	if e := l.usable(r.StudentID); e != nil {
		return providers.Enrollment{}, e
	}
	return l.removingPlatform.CreateEnrollment(ctx, r)
}

func (l adoptingPlatform) ChangeEnrollmentState(ctx context.Context, r providers.EnrollmentStateRequest) (providers.Enrollment, error) {
	if e := l.usable(r.StudentID); e != nil {
		return providers.Enrollment{}, e
	}
	return l.removingPlatform.ChangeEnrollmentState(ctx, r)
}

func (l adoptingPlatform) LaunchStudent(ctx context.Context, r providers.LaunchRequest) (providers.LaunchResult, error) {
	if e := l.usable(r.StudentID); e != nil {
		return providers.LaunchResult{}, e
	}
	return l.fakePlatform.LaunchStudent(ctx, r)
}

const oldAccount = "a1b2c3d4e5f60718293a4b5c6d7e8f90"

// oldLink is oldAccount as Provider Platforms saved it.
const oldLink = "a1b2c3d4-e5f6-0718-293a-4b5c6d7e8f90"

// useKolibri makes platform 1 a Kolibri served by an adoptingPlatform.
func useKolibri(f *fixture) adoptingPlatform {
	f.t.Helper()
	l := adoptingPlatform{removingPlatform: removingPlatform{f.remote}, owners: map[string][2]string{}, adopted: map[string]bool{}}
	d := f.remote.Descriptor()
	d.ID = "kolibri"
	registry, err := providers.NewRegistry(providers.Registration{
		Descriptor: d,
		Open: func(providers.Connection, http.RoundTripper) (providers.Connector, error) {
			return l, nil
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.cfg.Registry = registry
	f.h = Handler(f.cfg)
	f.setPlatform(1, map[string]any{"type": "kolibri"})
	return l
}

func (f *fixture) storedLink(user uint) string {
	f.t.Helper()
	var m models.UserMapping
	if err := f.db.Where("provider_platform_id=1 AND user_id=?", user).Take(&m).Error; err != nil {
		f.t.Fatal(err)
	}
	return m.ExternalUserID
}

func TestOldKolibriLinkIsTakenOverToEnrollAndLaunch(t *testing.T) {
	f := newFixture(t)
	l := useKolibri(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	l.owners[oldAccount] = [2]string{"101", "residentone"}
	f.link(1, 101, oldLink)
	// A dashed ID on another platform is that platform's own and stays.
	f.link(2, 101, oldLink)
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	if f.remote.created != 0 || f.remote.state("5:"+oldAccount) != "active" || !l.adopted[oldAccount] {
		t.Fatalf("created=%d enrollments=%v adopted=%v", f.remote.created, f.remote.enrollments, l.adopted)
	}
	if f.storedLink(101) != oldAccount || f.count("provider_user_mappings", "provider_platform_id=2 AND external_user_id=?", oldLink) != 1 {
		t.Fatal("link not converted, or another platform's changed:", f.storedLink(101))
	}
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	if w := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch"); w.Code != http.StatusSeeOther || f.remote.lastLaunch.StudentID != oldAccount {
		t.Fatal(w.Code, w.Body.String(), f.remote.lastLaunch.StudentID)
	}
}

func TestOldKolibriLinkIsTakenOverAtLaunch(t *testing.T) {
	f := newFixture(t)
	l := useKolibri(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	// The resident's link is one Provider Platforms saved.
	f.ok(central, "PUT", "/api/platform-provider/launch-configs", map[string]any{"provider_id": 1, "public_origin": platformOrigin})
	f.db.Exec("UPDATE provider_user_mappings SET external_user_id=? WHERE user_id=101", oldLink)
	l.owners[oldAccount] = [2]string{"101", "residentone"}
	if w := f.raw(residentOne, "GET", "/api/platform-provider/providers/1/courses/5/launch"); w.Code != http.StatusSeeOther || f.remote.lastLaunch.StudentID != oldAccount || !l.adopted[oldAccount] {
		t.Fatal(w.Code, w.Body.String(), f.remote.lastLaunch.StudentID)
	}
	if f.storedLink(101) != oldAccount {
		t.Fatal("link not converted:", f.storedLink(101))
	}
}

func TestOldKolibriLinkOfAnotherResidentIsRefused(t *testing.T) {
	f := newFixture(t)
	l := useKolibri(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	// The account's Identifier is resident 102's.
	l.owners[oldAccount] = [2]string{"102", "residentone"}
	f.link(1, 101, oldLink)
	code, msg, _ := f.enroll(101, "5")
	if code != http.StatusBadRequest || msg != providerMessages[providers.ErrAccountNotResidents] {
		t.Fatal(code, msg)
	}
	if l.adopted[oldAccount] || f.storedLink(101) != oldLink || len(f.remote.enrollments) != 0 {
		t.Fatal("used or converted an account that isn't the resident's")
	}
}

func TestWithdrawalCountsOldKolibriMembersAsMapped(t *testing.T) {
	f := newFixture(t)
	l := useKolibri(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	// Resident 102's class membership, made through Provider Platforms;
	// Kolibri lists it by the undashed ID.
	l.owners[oldAccount] = [2]string{"102", "residenttwo"}
	f.link(1, 102, oldLink)
	f.remote.enrollments = append(f.remote.enrollments, providersEnrollment("5:"+oldAccount, oldAccount, "5", "active"))
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/5/approval", map[string]string{"decision": "withdrawn"})
	if !f.worker().ProcessOne(context.Background()) {
		t.Fatal("no operation processed")
	}
	var op models.CourseOperation
	f.db.Where("action='suspend'").Take(&op)
	if op.Status != "confirmed" || f.remote.state("5:"+oldAccount) != "" || f.storedLink(102) != oldAccount {
		t.Fatalf("%+v state=%q link=%s", op, f.remote.state("5:"+oldAccount), f.storedLink(102))
	}
}

func TestEndAccessTakesOverAnOldKolibriLink(t *testing.T) {
	f := newFixture(t)
	l := useKolibri(f)
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if code, msg, _ := f.enroll(101, "5"); code != http.StatusOK {
		t.Fatal(code, msg)
	}
	// The enrollment is moved onto an account Provider Platforms linked.
	f.remote.mu.Lock()
	f.remote.enrollments = []providers.Enrollment{providersEnrollment("5:"+oldAccount, oldAccount, "5", "active")}
	f.remote.mu.Unlock()
	l.owners[oldAccount] = [2]string{"101", "residentone"}
	f.db.Exec("UPDATE provider_user_mappings SET external_user_id=? WHERE user_id=101", oldLink)
	f.db.Exec("UPDATE platform_course_assignments SET enrollment_id=? WHERE user_id=101", "5:"+oldAccount)
	f.ok(warden, "POST", "/api/platform-provider/providers/1/residents/101/end-access", map[string]any{})
	if f.remote.state("5:"+oldAccount) != "" || !l.adopted[oldAccount] || f.storedLink(101) != oldAccount {
		t.Fatal("End access didn't take the account over and remove the membership", f.remote.enrollments)
	}
}

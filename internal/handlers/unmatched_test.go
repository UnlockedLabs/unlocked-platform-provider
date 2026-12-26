package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/identity"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/database"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/models"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/rules"
)

// linkingPlatform is the fake with accounts staff may link by hand: "staff" is
// a teacher's and "nologin" has no single login.
type linkingPlatform struct{ *fakePlatform }

func (l *linkingPlatform) CheckLinkableAccount(_ context.Context, id string) (providers.LinkableAccount, error) {
	switch id {
	case "staff":
		return providers.LinkableAccount{}, providers.ErrStaffEnrollment
	case "nologin":
		return providers.LinkableAccount{}, providers.ErrAccountNotLinkable
	}
	return providers.LinkableAccount{LoginID: "77", LoginName: "login-" + id}, nil
}

type reviewWithLinks struct {
	review
	CanLink       bool           `json:"can_link"`
	LinkResidents []linkResident `json:"link_residents"`
}

func (f *fixture) review() reviewWithLinks {
	f.t.Helper()
	var rv reviewWithLinks
	if err := json.Unmarshal(f.ok(warden, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv); err != nil {
		f.t.Fatal(err)
	}
	return rv
}

const accounts = "/api/platform-provider/providers/1/accounts/"

// TestNotResidentAccountStopsBlocking checks an account staff mark as not a
// resident's is listed but no longer holds back enabling enforcement or a
// withdrawal, and holds them back again once the mark is undone.
func TestNotResidentAccountStopsBlocking(t *testing.T) {
	f := newFixture(t)
	f.subscribe("non_reusable", 3)
	f.link(1, 101, "500")
	vendor := providersEnrollment("e2", "900", "6", "active")
	vendor.StudentName = "Vendor Test"
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "500", "5", "active"), vendor}
	rv := f.review()
	if rv.Unresolved != 1 || len(rv.Accounts) != 1 || rv.CanLink || len(rv.LinkResidents) != 0 {
		t.Fatalf("%+v", rv)
	}
	if a := rv.Accounts[0]; a.ID != "900" || a.Name != "Vendor Test" || len(a.Courses) != 1 || a.Courses[0] != "Welding" || a.NotResident {
		t.Fatalf("%+v", a)
	}
	before := rv.Token
	f.refused(warden, "PUT", accounts+"500/not-resident", nil, msgAccountNotReviewed)
	f.ok(warden, "PUT", accounts+"900/not-resident", nil)
	f.ok(warden, "PUT", accounts+"900/not-resident", nil)
	f.refused(warden, "POST", "/api/platform-provider/providers/1/access/enable", map[string]any{"token": before, "confirm": true}, "Course approvals or enrollments changed; review again")
	rv = f.review()
	if rv.Unresolved != 0 || len(rv.Accounts) != 1 || !rv.Accounts[0].NotResident {
		t.Fatalf("%+v", rv)
	}

	f.ok(warden, "DELETE", accounts+"900/not-resident", nil)
	// A repeat, as after a timeout, finds it done.
	f.ok(warden, "DELETE", accounts+"900/not-resident", nil)
	if rv = f.review(); rv.Unresolved != 1 || rv.Accounts[0].NotResident {
		t.Fatalf("%+v", rv)
	}

	f.ok(warden, "PUT", accounts+"900/not-resident", nil)
	f.approve("6")
	f.enroll(102, "6")
	f.ok(warden, "PATCH", "/api/platform-provider/providers/1/courses/6/approval", map[string]string{"decision": "withdrawn"})
	f.worker().ProcessOne(context.Background())
	var op models.CourseOperation
	f.db.Where("action='suspend' AND course_id='6'").Order("id DESC").Take(&op)
	if op.Status != "confirmed" || op.Unresolved != 0 {
		t.Fatalf("a marked account held the withdrawal: %+v", op)
	}
}

// TestLinkUnmatchedAccount checks staff can link an unmatched account to a
// resident who has none, which removes its mark, and keep one of an
// ambiguous account's residents once the others have nothing open.
func TestLinkUnmatchedAccount(t *testing.T) {
	f := newFixture(t)
	f.remote.wrapped = &linkingPlatform{fakePlatform: f.remote}
	coreExec(t, f.owner, `INSERT INTO public.users(id,username,name_first,name_last,role,kratos_id,facility_id) VALUES
		(104,'residentfour','Resident','Four','student','k-104',1),
		(105,'residentfive','Resident','Five','student','k-105',1)`)
	f.subscribe("non_reusable", 3)
	f.link(1, 101, "500")
	f.link(1, 104, "950")
	f.link(1, 105, "950")
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "900", "5", "active"), providersEnrollment("e2", "950", "5", "active"),
		providersEnrollment("e3", "staff", "5", "active"), providersEnrollment("e4", "nologin", "5", "active")}
	rv := f.review()
	if rv.Unresolved != 4 || !rv.CanLink || len(rv.LinkResidents) != 1 || rv.LinkResidents[0].ID != 102 {
		t.Fatalf("%+v", rv)
	}
	if a := rv.Accounts[1]; a.ID != "950" || len(a.Residents) != 2 || a.Residents[0].Name == "" {
		t.Fatalf("%+v", a)
	}
	f.ok(warden, "PUT", accounts+"900/not-resident", nil)
	// 102 and 105 once had another account; its enrollments aren't theirs.
	for _, a := range []models.CourseAssignment{{ProviderID: 1, FacilityID: 1, CourseID: "5", UserID: 102, EnrollmentID: "old-102", Desired: "inactive", Observed: "inactive"}, {ProviderID: 1, FacilityID: 1, CourseID: "5", UserID: 105, EnrollmentID: "old-105", Desired: "inactive", Observed: "inactive"}} {
		if err := f.db.Create(&a).Error; err != nil {
			t.Fatal(err)
		}
	}

	link := func(account string, _ uint) string { return accounts + account + "/link" }
	f.refused(warden, "PUT", link("900", 0), map[string]any{"user_id": 101}, "This resident already has an account on this platform")
	f.refused(warden, "PUT", link("900", 0), map[string]any{"user_id": 103}, "Choose an active resident at this facility")
	f.refused(warden, "PUT", link("staff", 0), map[string]any{"user_id": 102}, "This platform account is an admin or has a teacher, TA, designer or observer enrollment, so it can't be linked to a resident.")
	f.refused(warden, "PUT", link("nologin", 0), map[string]any{"user_id": 102}, providerMessages[providers.ErrAccountNotLinkable])
	f.ok(warden, "PUT", link("900", 0), map[string]any{"user_id": 102})
	var m models.UserMapping
	f.db.Where("user_id=102 AND provider_platform_id=1").Take(&m)
	if m.ExternalUserID != "900" || m.ExternalUsername != "login-900" || m.ExternalLoginID == nil || *m.ExternalLoginID != "77" {
		t.Fatalf("%+v", m)
	}
	if f.count("platform_course_assignments", "user_id=102") != 0 {
		t.Fatal("assignment of the old account kept after linking")
	}
	if f.count("platform_non_resident_accounts", "external_user_id='900'") != 0 {
		t.Fatal("mark kept after linking")
	}
	// A repeat, as after a timeout, finds it done; another resident is
	// refused, as the account has left the review.
	f.ok(warden, "PUT", link("900", 0), map[string]any{"user_id": 102})
	f.refused(warden, "PUT", link("900", 0), map[string]any{"user_id": 101}, msgAccountNotReviewed)

	f.refused(warden, "PUT", accounts+"950/not-resident", nil, "This account is linked to a resident, so it can't be marked as not a resident")
	f.refused(warden, "PUT", link("950", 0), map[string]any{"user_id": 101}, "Choose one of the residents this account is linked to")
	op := models.CourseOperation{Key: "open-105", ProviderID: 1, FacilityID: 1, CourseID: "5", UserID: 105, Action: "suspend", ActorID: 8, Status: "failed"}
	if err := f.db.Create(&op).Error; err != nil {
		t.Fatal(err)
	}
	f.refused(warden, "PUT", link("950", 0), map[string]any{"user_id": 104}, "Another resident linked to this account still has a seat or a course change on this platform. End their access first, or finish or dismiss the change.")
	f.db.Model(&op).Update("status", "cancelled")
	f.remote.enrollments = f.remote.enrollments[:2]
	f.ok(warden, "PUT", link("950", 0), map[string]any{"user_id": 104})
	if f.count("provider_user_mappings", "external_user_id='950' AND deleted_at IS NULL") != 1 || f.count("provider_user_mappings", "user_id=104 AND external_user_id='950' AND deleted_at IS NULL") != 1 {
		t.Fatal("ambiguous account not left with the chosen resident")
	}
	if f.count("platform_course_assignments", "user_id=105") != 0 {
		t.Fatal("assignment of the dropped link kept")
	}
	if rv = f.review(); rv.Unresolved != 0 || len(rv.Accounts) != 0 {
		t.Fatalf("%+v", rv)
	}
}

// TestOnlyTheFacilitysUnmatchedAccountsCanBeLinkedOrMarked checks staff can
// link or mark only an account in their facility's review, not any student
// account on the platform, and undo only their own facility's marks.
func TestOnlyTheFacilitysUnmatchedAccountsCanBeLinkedOrMarked(t *testing.T) {
	f := newFixture(t)
	f.remote.wrapped = &linkingPlatform{fakePlatform: f.remote}
	f.subscribe("non_reusable", 3)
	// 960 is Resident Three's, at facility 2; 970 is enrolled nowhere.
	f.link(1, 103, "960")
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "900", "5", "active"), providersEnrollment("e2", "960", "5", "active")}
	for _, account := range []string{"960", "970"} {
		f.refused(warden, "PUT", accounts+account+"/link", map[string]any{"user_id": 102}, msgAccountNotReviewed)
		f.refused(warden, "PUT", accounts+account+"/not-resident", nil, msgAccountNotReviewed)
	}
	if f.count("provider_user_mappings", "user_id=102") != 0 || f.count("platform_non_resident_accounts", "true") != 0 {
		t.Fatal("an account outside the review was linked or marked")
	}

	// A mark facility 2 made is theirs to undo, or a system admin's.
	coreExec(t, f.owner, `INSERT INTO provider.platform_non_resident_accounts(provider_id,external_user_id,facility_id,actor_id) VALUES (1,'900',2,9)`)
	f.refused(warden, "DELETE", accounts+"900/not-resident", nil, "This account was marked as not a resident at another facility. Only staff there can undo it.")
	f.ok(central, "DELETE", accounts+"900/not-resident", nil)
	f.ok(warden, "PUT", accounts+"900/not-resident", nil)
	f.ok(warden, "DELETE", accounts+"900/not-resident", nil)
}

// TestKeepingOneLinkOfAnAccountSharedAcrossFacilities checks staff can keep
// their resident's link to an account also linked to another facility's
// resident, who has nothing open on the platform.
func TestKeepingOneLinkOfAnAccountSharedAcrossFacilities(t *testing.T) {
	f := newFixture(t)
	f.remote.wrapped = &linkingPlatform{fakePlatform: f.remote}
	f.subscribe("non_reusable", 3)
	f.link(1, 102, "950")
	f.link(1, 103, "950")
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "950", "5", "active")}
	// Facility 1's staff see facility 2's resident without their name; a
	// system admin sees both names.
	names := func(c *identity.Claims) map[uint]string {
		var rv reviewWithLinks
		if err := json.Unmarshal(f.ok(c, "POST", "/api/platform-provider/providers/1/access/review", nil), &rv); err != nil {
			t.Fatal(err)
		}
		got := map[uint]string{}
		for _, res := range rv.Accounts[0].Residents {
			got[res.ID] = res.Name
		}
		return got
	}
	if got := names(warden); len(got) != 2 || got[102] == "" || got[103] != "" {
		t.Fatalf("facility staff were shown %v", got)
	}
	if got := names(central); got[102] == "" || got[103] == "" {
		t.Fatalf("system admin was shown %v", got)
	}
	// Facility 2's resident loses their link, so the link waits for
	// facility 2's lock.
	held, err := f.owner.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('platform-access/1/2',0))`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.ok(warden, "PUT", accounts+"950/link", map[string]any{"user_id": 102})
	}()
	select {
	case <-done:
		t.Fatal("linked without facility 2's lock")
	case <-time.After(500 * time.Millisecond):
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if f.count("provider_user_mappings", "external_user_id='950' AND deleted_at IS NULL") != 1 || f.count("provider_user_mappings", "user_id=102 AND deleted_at IS NULL") != 1 {
		t.Fatal("shared account not left with facility 1's resident")
	}
}

// TestTwoFacilitiesLinkingOneAccount checks a link waits for another
// facility linking the same account, then is refused, so the account isn't
// linked twice.
func TestTwoFacilitiesLinkingOneAccount(t *testing.T) {
	f := newFixture(t)
	f.remote.wrapped = &linkingPlatform{fakePlatform: f.remote}
	f.subscribe("non_reusable", 3)
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "900", "5", "active")}
	// Facility 2 is linking the account to its resident and hasn't
	// committed yet.
	held, err := f.owner.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('platform-account/1/900',0))`); err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(`INSERT INTO provider.provider_user_mappings(provider_platform_id,user_id,external_user_id,external_username,created_at,updated_at) VALUES (1,103,'900','login-900',now(),now())`); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.refused(warden, "PUT", accounts+"900/link", map[string]any{"user_id": 102}, "This account is already linked to a resident. Review again to see it.")
	}()
	select {
	case <-done:
		t.Fatal("linked without waiting for the other facility")
	case <-time.After(500 * time.Millisecond):
	}
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	<-done
	if f.count("provider_user_mappings", "external_user_id='900' AND deleted_at IS NULL") != 1 {
		t.Fatal("account linked twice")
	}
}

// TestLinkWhileRestrictionsAreOnMovesTheAccountsEnrollments checks an
// account linked after enforcement is on has its enrollments in approved
// courses recorded, as turning enforcement on records existing ones, and
// moved to the resident role; its resident can't open courses until then.
func TestLinkWhileRestrictionsAreOnMovesTheAccountsEnrollments(t *testing.T) {
	f := newFixture(t)
	f.remote.wrapped = &linkingPlatform{fakePlatform: f.remote}
	f.subscribe("non_reusable", 3)
	f.approve("5")
	if err := f.db.Create(&models.CourseSetting{ProviderID: 1, FacilityID: 1, Enabled: true, ActorID: 8}).Error; err != nil {
		t.Fatal(err)
	}
	f.remote.enrollments = []providersEnrollmentT{providersEnrollment("e1", "900", "5", "active"), providersEnrollment("e6", "900", "6", "active")}
	f.remote.roles["e1"] = "student"
	f.ok(warden, "PUT", accounts+"900/link", map[string]any{"user_id": 102})

	var rows []models.CourseAssignment
	f.db.Where("user_id=102").Find(&rows)
	if len(rows) != 1 || rows[0].EnrollmentID != "e1" || rows[0].Desired != "active" || rows[0].Observed != "active" {
		t.Fatalf("linked account's enrollments not recorded: %+v", rows)
	}
	store := database.NewDB(f.db, nil)
	blocked := func() bool {
		return errors.Is(rules.CheckResidentRestrictions(context.Background(), store, 1, 1, 102), database.ErrRoleMovePending)
	}
	if f.count("platform_course_operations", "action='move_role' AND user_id=102 AND course_id='5' AND status='pending'") != 1 || !blocked() {
		t.Fatal("move to the resident role not queued with the link")
	}
	f.drain()
	if f.count("platform_course_operations", "action='move_role' AND user_id=102 AND status='confirmed'") != 1 || blocked() {
		t.Fatal("move not made")
	}
	f.db.Where("user_id=102").Find(&rows)
	if len(rows) != 1 || f.remote.roles[rows[0].EnrollmentID] == "student" {
		t.Fatalf("enrollment left under the unrestricted role: %+v %v", rows, f.remote.roles)
	}
}

package platpro

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"unlocked-platform-provider/internal/providers"
	"unlocked-platform-provider/internal/providers/canvas"
)

// handleInstitution is an institution's platforms, seat counts, residents,
// seats, active course enrollments and recent enrollment requests.
func (s *server) handleInstitution(w http.ResponseWriter, r *http.Request) error {
	f, e := workflowFacility(r)
	if e != nil {
		return e
	}
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	active, e := s.activePlatforms(ctx)
	if e != nil {
		return e
	}
	// gorm fills an embedded struct only when its type name is exported.
	type AllocationFields allocation
	type platformRow struct {
		AllocationFields `gorm:"embedded"`
		Name             string `json:"name" gorm:"-"`
		Type             string `json:"type" gorm:"-"`
		Used             int    `json:"used"`
		Available        int    `json:"available" gorm:"-"`
		EnrollmentPaused bool   `json:"enrollment_paused" gorm:"-"`
	}
	all := []platformRow{}
	e = db.Table("lms_allocations a").Select("a.*,(SELECT count(*) FROM lms_seat_assignments s WHERE s.allocation_id=a.id AND s.status <> 'released') AS used").Where("a.facility_id=? AND a.enabled", f).Scan(&all).Error
	if e != nil {
		return e
	}
	rows := []platformRow{}
	for _, row := range all {
		p, ok := active[row.ProviderID]
		if !ok {
			continue
		}
		row.Name, row.Type = p.Name, string(p.Type)
		row.Available = row.Quantity - row.Used
		if _, err := residentPolicyRole(db, row.ProviderID, f); err != nil {
			row.EnrollmentPaused = true
		}
		if e := checkSubscription(db, allocation(row.AllocationFields)); e != nil {
			row.Available = 0
		}
		if row.StartsAt != nil && (time.Now().Before(*row.StartsAt) || !time.Now().Before(*row.EndsAt)) {
			row.Available = 0
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	residents := []resident{}
	if e = db.Where("facility_id=? AND role=? AND deactivated_at IS NULL", f, users.Student).Order("name_last,name_first").Find(&residents).Error; e != nil {
		return e
	}
	type seatView struct {
		UserID     uint   `json:"user_id"`
		ProviderID uint   `json:"provider_id"`
		Status     string `json:"status"`
	}
	seats := []seatView{}
	if e = db.Table("lms_seat_assignments s").Select("s.user_id,a.provider_id,s.status").Joins("JOIN lms_allocations a ON a.id=s.allocation_id").Where("a.facility_id=?", f).Scan(&seats).Error; e != nil {
		return e
	}
	requests := []enrollmentRequest{}
	if e = db.Where("facility_id=?", f).Order("id DESC").Limit(100).Find(&requests).Error; e != nil {
		return e
	}
	// Residents' active course enrollments, so the page can tell who is
	// already enrolled in a course instead of offering to enroll them again.
	type enrollmentView struct {
		ProviderID uint   `json:"provider_id"`
		UserID     uint   `json:"user_id"`
		CourseID   string `json:"course_id"`
	}
	enrollments := []enrollmentView{}
	if e = db.Model(&courseAssignment{}).Select("provider_id,user_id,course_id").Where("facility_id=? AND desired='active'", f).Scan(&enrollments).Error; e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]any{"platforms": rows, "residents": residents, "requests": requests, "seats": seats, "enrollments": enrollments, "facility_id": f})
	return nil
}

// enrollmentGate is every check an enrollment repeats under the scope lock:
// active resident, approved course, enabled allocation with a current
// subscription and term, verified restrictions, and a seat, which it reserves
// when the resident has none.
func enrollmentGate(tx *gorm.DB, p platform, f, user, actor uint, course string) (resident, seat, error) {
	var res resident
	var st seat
	if tx.Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", user, f, users.Student).First(&res).Error != nil {
		return res, st, fail("Choose an active resident at this facility")
	}
	var policy coursePolicy
	if tx.Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved'", p.ID, f, course).First(&policy).Error != nil {
		return res, st, fail("The course must be approved for this facility")
	}
	var a allocation
	if tx.Where("provider_id=? AND facility_id=? AND enabled", p.ID, f).First(&a).Error != nil {
		return res, st, fail("Seats must be allocated for this platform and facility")
	}
	if _, e := residentPolicyRole(tx, p.ID, f); e != nil {
		return res, st, e
	}
	if e := checkSubscription(tx, a); e != nil {
		return res, st, e
	}
	if a.StartsAt != nil && (time.Now().Before(*a.StartsAt) || !time.Now().Before(*a.EndsAt)) {
		return res, st, fail("The license term is not active")
	}
	err := tx.Where("allocation_id=? AND user_id=?", a.ID, res.ID).First(&st).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return res, st, err
	}
	if st.Status == "ending" {
		return res, st, fail("This resident's access is still closing. Try again once it has ended.")
	}
	// A consumed seat (one resident per seat) stays this resident's and stays
	// counted, so enrolling them again reopens it without using another.
	if st.Status == "consumed" {
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if e := tx.Save(&st).Error; e != nil {
			return res, st, e
		}
	}
	if st.ID == 0 || st.Status == "released" {
		var used int64
		if e := tx.Model(&seat{}).Where("allocation_id=? AND status<>'released'", a.ID).Count(&used).Error; e != nil {
			return res, st, e
		}
		if used >= int64(a.Quantity) {
			return res, st, fail("No seats remain in this facility's allocation")
		}
		st.AllocationID = a.ID
		st.UserID = res.ID
		st.Status = "reserved"
		st.ActorID = actor
		st.UpdatedAt = time.Now()
		if e := tx.Save(&st).Error; e != nil {
			return res, st, e
		}
	}
	return res, st, nil
}

// ensureAccount makes sure the resident has an LMS account at the platform:
// the one already linked in provider_user_mappings, else a new account created
// through the connector. The link is committed on its own, so an account
// created at the LMS is never forgotten when a later step fails.
func (s *server) ensureAccount(ctx context.Context, p platform, c providers.Connector, f, user, actor uint) error {
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		if _, found, e := accountFor(tx, p.ID, user); e != nil || found {
			return e
		}
		var res resident
		if tx.Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", user, f, users.Student).First(&res).Error != nil {
			return fail("Choose an active resident at this facility")
		}
		if res.KratosID == nil || *res.KratosID == "" {
			return fail("Resident has no UnlockEd login identity")
		}
		if e := require(c, providers.OpCreateStudent); e != nil {
			return e
		}
		created, e := c.CreateStudent(ctx, providers.StudentRequest{
			ExternalID: *res.KratosID, UserNumber: strconv.FormatUint(uint64(res.ID), 10),
			DisplayName: strings.TrimSpace(res.NameFirst + " " + res.NameLast),
			Username:    res.Username, FirstName: res.NameFirst, LastName: res.NameLast,
			Options: platformOptions(p),
		})
		if e != nil {
			return providerFailed(providers.OpCreateStudent, e, "The resident's LMS account could not be created")
		}
		if created.ID == "" {
			return fail("The LMS did not return the resident's account")
		}
		m := userMapping{ProviderPlatformID: p.ID, UserID: res.ID, ExternalUserID: created.ID, ExternalUsername: res.Username, CreateUserID: &actor, UpdateUserID: &actor}
		if created.LoginID != "" {
			m.ExternalLoginID = &created.LoginID
			// The login signs in through the platform's sign-on provider, as
			// Provider Platforms recorded such logins.
			if p.ExternalAuthProviderID != "" {
				m.AuthenticationProviderStatus = authStatusOpenIDConnect
			}
		}
		return linkAccount(tx, &m)
	})
}

func (s *server) handleResidentEnroll(w http.ResponseWriter, r *http.Request) error {
	p, f, c, e := s.accessScope(r)
	if e != nil {
		return e
	}
	var in struct {
		UserID   uint   `json:"user_id"`
		CourseID string `json:"course_id"`
	}
	if !decode(w, r, 2048, &in) || in.UserID == 0 || in.CourseID == "" || len(in.CourseID) > 128 {
		return fail("Select an existing resident and approved course")
	}
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	var residentCount int64
	if err := db.Model(&resident{}).Where("id=? AND facility_id=? AND role=? AND deactivated_at IS NULL", in.UserID, f, users.Student).Count(&residentCount).Error; err != nil {
		return err
	}
	if residentCount != 1 {
		return fail("Choose an active resident at this facility")
	}
	// The request is durable before any remote change; a retry uses the same
	// resident/course key.
	var req enrollmentRequest
	e = db.Clauses(clause.OnConflict{DoNothing: true}).Create(&enrollmentRequest{ProviderID: p.ID, FacilityID: f, UserID: in.UserID, CourseID: in.CourseID, ActorID: c.UserID, Status: "pending"}).Error
	if e == nil {
		e = db.Where("provider_id=? AND facility_id=? AND user_id=? AND course_id=?", p.ID, f, in.UserID, in.CourseID).First(&req).Error
	}
	if e != nil {
		return e
	}
	// Enrolling a resident again after their access ended, or after the
	// course was withdrawn, reopens their earlier enrollment; its request
	// records this attempt.
	var ended int64
	if e := db.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND desired<>'active'", p.ID, f, in.CourseID, in.UserID).Count(&ended).Error; e != nil {
		return e
	}
	failed := func(e error) error {
		msg := "The enrollment could not be completed"
		var ue userError
		if errors.As(e, &ue) {
			msg = string(ue)
		}
		q := db.Model(&req)
		if ended == 0 {
			q = q.Where("status <> ?", "succeeded")
		}
		if err := q.Updates(map[string]any{"status": "failed", "message": msg, "updated_at": time.Now()}).Error; err != nil {
			return err
		}
		return e
	}
	conn, e := s.enrollmentConnector(ctx, p)
	if e != nil {
		return failed(e)
	}
	sp, signIn := signInProvisioning(conn)
	// 1. Reserve a seat.
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		_, _, e := enrollmentGate(tx, p, f, in.UserID, c.UserID, in.CourseID)
		return e
	})
	if e != nil {
		return failed(e)
	}
	// 2. Make sure the resident has an LMS account, recorded durably. On a
	// sign-in provisioning platform the account is the one the resident's
	// first sign-in created, if they've signed in.
	if signIn {
		_, _, e = s.linkSignedIn(ctx, p, sp, f, in.UserID)
	} else {
		e = s.ensureAccount(ctx, p, conn, f, in.UserID, c.UserID)
	}
	if e != nil {
		return failed(e)
	}
	// 3. Enroll, then record the seat, assignment and request together.
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		res, st, e := enrollmentGate(tx, p, f, in.UserID, c.UserID, in.CourseID)
		if e != nil {
			return e
		}
		var pendingSuspensions int64
		if e := tx.Model(&courseOperation{}).Where("provider_id=? AND facility_id=? AND course_id=? AND action='suspend' AND status IN ?", p.ID, f, in.CourseID, []string{"pending", "running", "failed"}).Count(&pendingSuspensions).Error; e != nil {
			return e
		}
		if pendingSuspensions > 0 {
			return fail("Resolve pending course suspensions before enrolling residents")
		}
		var existing courseAssignment
		if e := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=?", p.ID, f, in.CourseID, res.ID).Order("id DESC").First(&existing).Error; e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		var result providers.Enrollment
		if existing.ID != 0 && existing.Desired != "active" {
			if existing.Observed != "inactive" {
				return fail("The resident's earlier access to this course is still closing. Try again once it has ended.")
			}
			result, e = reenrollAtPlatform(ctx, tx, p, conn, f, res.ID, existing)
		} else {
			result, e = enrollAtPlatform(ctx, tx, p, conn, f, res.ID, in.CourseID)
		}
		if e != nil {
			return e
		}
		// One assignment per resident and course: an earlier one under
		// another enrollment ID (a placeholder awaiting first sign-in, or a
		// Canvas enrollment replaced since) is superseded.
		if e := tx.Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND enrollment_id<>?", p.ID, f, in.CourseID, res.ID, result.ID).Delete(&courseAssignment{}).Error; e != nil {
			return e
		}
		st.Status = "active"
		st.UpdatedAt = time.Now()
		if e := tx.Save(&st).Error; e != nil {
			return e
		}
		assignment := courseAssignment{ProviderID: p.ID, FacilityID: f, CourseID: in.CourseID, UserID: res.ID, EnrollmentID: result.ID, Desired: "active", Observed: result.State, UpdatedAt: time.Now()}
		if e := tx.Where("provider_id=? AND facility_id=? AND enrollment_id=?", p.ID, f, result.ID).Assign(assignment).FirstOrCreate(&assignment).Error; e != nil {
			return e
		}
		req.Status = "succeeded"
		req.Message = "Enrollment verified in the LMS"
		if result.State == observedAwaitingSignIn {
			req.Message = "Enrolled. The resident's platform account and course access are created the first time they open the course from UnlockEd."
		}
		req.EnrollmentID = result.ID
		req.ActorID = c.UserID
		req.UpdatedAt = time.Now()
		return tx.Save(&req).Error
	})
	if e != nil {
		// Failure is visible and retryable; the recorded account link prevents
		// a duplicate LMS account on retry.
		return failed(e)
	}
	writeData(w, http.StatusOK, req)
	return nil
}

// reenrollAtPlatform gives a resident back a course whose enrollment was
// suspended when their access ended or the course was withdrawn. A platform
// that keeps suspended enrollments (Canvas) reactivates the one it has, as a
// resume does; Kolibri, which removes them, and sign-in provisioning
// platforms enroll as for a first enrollment.
func reenrollAtPlatform(ctx context.Context, tx *gorm.DB, p platform, conn providers.Connector, f, user uint, existing courseAssignment) (providers.Enrollment, error) {
	_, removes := conn.(providers.SuspendRemoves)
	_, signIn := signInProvisioning(conn)
	if removes || signIn || existing.EnrollmentID == "" {
		return enrollAtPlatform(ctx, tx, p, conn, f, user, existing.CourseID)
	}
	account, found, e := accountFor(tx, p.ID, user)
	if e != nil {
		return providers.Enrollment{}, e
	}
	if !found {
		return providers.Enrollment{}, fail("LMS account link changed; retry the enrollment")
	}
	if _, e := residentPolicyRole(tx, p.ID, f); e != nil {
		return providers.Enrollment{}, e
	}
	if e := require(conn, providers.OpChangeEnrollmentState); e != nil {
		return providers.Enrollment{}, e
	}
	result, e := conn.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: account.ExternalUserID, CourseID: existing.CourseID, EnrollmentID: existing.EnrollmentID, State: "active"})
	if e != nil {
		return providers.Enrollment{}, providerFailed(providers.OpChangeEnrollmentState, e, "The LMS enrollment could not be reactivated")
	}
	if result.ID == "" || result.State != "active" {
		return providers.Enrollment{}, fail("The LMS did not confirm an active enrollment")
	}
	return result, nil
}

// RestrictionReferenceOption is the EnrollmentRequest option that carries the
// verified restriction reference (RestrictionResult.Reference) for the
// resident's institution, so the connector can enroll under it.
const RestrictionReferenceOption = canvas.OptionRestrictionReference

func (s *server) handleEndAccess(w http.ResponseWriter, r *http.Request) error {
	p, f, c, e := s.accessScope(r)
	if e != nil {
		return e
	}
	user, ok := pathID(r, "user")
	if !ok {
		return fail("Choose an existing resident")
	}
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	var st seat
	var a allocation
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		var res resident
		if tx.Where("id=? AND facility_id=? AND role=?", user, f, users.Student).First(&res).Error != nil {
			return fail("Resident is outside this facility")
		}
		if tx.Where("provider_id=? AND facility_id=?", p.ID, f).First(&a).Error != nil {
			return fail("Allocation not found")
		}
		if tx.Where("allocation_id=? AND user_id=?", a.ID, user).First(&st).Error != nil {
			return fail("Resident has no assigned seat")
		}
		if st.Status == "released" || st.Status == "consumed" {
			return nil
		}
		st.Status = "ending"
		st.ActorID = c.UserID
		st.UpdatedAt = time.Now()
		if e := tx.Save(&st).Error; e != nil {
			return e
		}
		return tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=?", p.ID, f, user).Updates(map[string]any{"desired": "inactive", "updated_at": time.Now()}).Error
	})
	if e != nil {
		return e
	}
	if st.Status == "released" || st.Status == "consumed" {
		writeData(w, http.StatusOK, map[string]string{"status": st.Status})
		return nil
	}
	conn, e := s.connector(p, providers.OpListCourses)
	if e != nil {
		return e
	}
	options, e := s.facilityOptions(ctx, p, conn, f)
	if e != nil {
		return e
	}
	for _, op := range []providers.Operation{providers.OpListEnrollments, providers.OpChangeEnrollmentState} {
		if e := require(conn, op); e != nil {
			return e
		}
	}
	// On a sign-in provisioning platform the resident may have signed in
	// since the last check; link the account their sign-in created first.
	sp, signIn := signInProvisioning(conn)
	if signIn {
		if _, _, e := s.linkSignedIn(ctx, p, sp, f, user); e != nil {
			return e
		}
	}
	e = db.Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, f); e != nil {
			return e
		}
		var res resident
		if tx.Where("id=? AND facility_id=? AND role=?", user, f, users.Student).First(&res).Error != nil {
			return fail("Resident changed facility; seat closure requires review")
		}
		// A reserved seat without a recorded link may have an unknown remote outcome.
		account, found, err := accountFor(tx, p.ID, user)
		if err != nil {
			return err
		}
		// The resident's enrollments at the platform. On a sign-in
		// provisioning platform they're read from the resident's own
		// account, and a resident who never signed in has none.
		var rows []providers.Enrollment
		switch {
		case !found && !signIn:
			return fail("LMS account link must be reconciled before releasing this seat")
		case signIn && found:
			list, e := sp.StudentEnrollments(ctx, account.ExternalUserID)
			if e != nil {
				return providerFailed(providers.OpListEnrollments, e, "LMS enrollments could not be listed; the seat remains assigned")
			}
			rows = list
		case !signIn:
			courses, e := conn.ListCourses(ctx, providers.CourseQuery{Options: options})
			if e != nil {
				return providerFailed(providers.OpListCourses, e, "LMS courses could not be listed; the seat remains assigned")
			}
			for _, course := range courses {
				list, e := conn.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: course.ID, Options: options})
				if e != nil {
					return providerFailed(providers.OpListEnrollments, e, "LMS enrollments could not be listed; the seat remains assigned")
				}
				for _, row := range list {
					if row.StudentID == account.ExternalUserID {
						row.CourseID = course.ID
						rows = append(rows, row)
					}
				}
			}
		}
		for _, row := range rows {
			if row.State != "inactive" {
				verified, e := conn.ChangeEnrollmentState(ctx, providers.EnrollmentStateRequest{StudentID: row.StudentID, CourseID: row.CourseID, EnrollmentID: row.ID, State: "inactive"})
				if e != nil || verified.State != "inactive" {
					if e != nil {
						slog.Warn("platform request failed", "operation", providers.OpChangeEnrollmentState, "error", e)
					}
					return fail("LMS suspension is not confirmed; the seat remains assigned")
				}
			}
			if e := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND enrollment_id=?", p.ID, f, user, row.ID).Updates(map[string]any{"desired": "inactive", "observed": "inactive", "updated_at": time.Now()}).Error; e != nil {
				return e
			}
		}
		// Courses still awaiting a first sign-in were never created at the
		// platform.
		if e := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND user_id=? AND observed=?", p.ID, f, user, observedAwaitingSignIn).Updates(map[string]any{"desired": "inactive", "observed": "inactive", "updated_at": time.Now()}).Error; e != nil {
			return e
		}
		st.Status = "consumed"
		if a.Policy == "term_reusable" {
			st.Status = "released"
		}
		st.UpdatedAt = time.Now()
		if e := tx.Save(&st).Error; e != nil {
			return e
		}
		return tx.Create(&courseEvent{ProviderID: p.ID, FacilityID: f, UserID: user, ActorID: c.UserID, Action: "platform_access_ended_" + st.Status}).Error
	})
	if e != nil {
		return e
	}
	writeData(w, http.StatusOK, map[string]string{"status": st.Status})
	return nil
}

// currentAccessSQL is the condition, over lms_course_assignments a, that the
// resident's assignment is approved, active on both sides (or awaiting the
// first sign-in that creates it at the platform), on an enabled
// allocation with an active seat, and within the allocation's term and its
// subscription's dates.
const currentAccessJoins = "JOIN lms_course_policies cp ON cp.provider_id=a.provider_id AND cp.facility_id=a.facility_id AND cp.course_id=a.course_id AND cp.decision='approved' " +
	"JOIN lms_allocations al ON al.provider_id=a.provider_id AND al.facility_id=a.facility_id AND al.enabled " +
	"JOIN lms_seat_assignments ss ON ss.allocation_id=al.id AND ss.user_id=a.user_id AND ss.status='active' " +
	"LEFT JOIN lms_subscriptions sub ON sub.id=al.subscription_id"

const currentAccessWhere = "a.desired='active' AND a.observed IN ('active','awaiting_sign_in') AND (al.starts_at IS NULL OR (al.starts_at<=now() AND al.ends_at>now())) AND (al.subscription_id IS NULL OR (sub.id IS NOT NULL AND (sub.starts_at IS NULL OR sub.starts_at<=now()) AND (sub.ends_at IS NULL OR sub.ends_at>now())))"

func (s *server) handleMyLearning(w http.ResponseWriter, r *http.Request) error {
	c := callerClaims(r)
	if c.Role != users.Student {
		return fail("Resident access only")
	}
	ctx := r.Context()
	db := s.DB.WithContext(ctx)
	active, e := s.activePlatforms(ctx)
	if e != nil {
		return e
	}
	type entry struct {
		ProviderID         uint   `json:"provider_id"`
		Platform           string `json:"platform" gorm:"-"`
		CourseID           string `json:"course_id"`
		EnrollmentID       string `json:"enrollment_id"`
		LaunchReady        bool   `json:"launch_ready"`
		RestrictionMessage string `json:"restriction_message,omitempty" gorm:"-"`
		CourseName         string `json:"course_name" gorm:"-"`
	}
	all := []entry{}
	e = db.Table("lms_course_assignments a").
		Select("a.provider_id,a.course_id,a.enrollment_id,EXISTS(SELECT 1 FROM lms_launch_configs lc JOIN provider_user_mappings m ON m.provider_platform_id=lc.provider_id AND m.user_id=a.user_id AND m.deleted_at IS NULL WHERE lc.provider_id=a.provider_id) AS launch_ready").
		Joins(currentAccessJoins).
		Where("a.user_id=? AND a.facility_id=? AND "+currentAccessWhere, c.UserID, c.FacilityID).
		Order("a.provider_id,a.course_id").Scan(&all).Error
	if e != nil {
		return e
	}
	rows := []entry{}
	for _, row := range all {
		p, ok := active[row.ProviderID]
		if !ok {
			continue
		}
		row.Platform = p.Name
		if row.LaunchReady {
			if _, err := s.connector(p, providers.OpLaunchStudent); err != nil {
				row.LaunchReady = false
			}
		}
		if _, err := residentPolicyRole(db, row.ProviderID, c.FacilityID); err != nil {
			row.LaunchReady = false
			row.RestrictionMessage = "This platform's resident feature restrictions need attention. Launch is temporarily unavailable."
		}
		rows = append(rows, row)
	}
	catalog, err := s.approvedCatalog(ctx, c.FacilityID, active)
	if err != nil {
		return err
	}
	available := []availableCourse{}
	assigned := map[uint]map[string]bool{}
	names := map[uint]map[string]string{}
	for _, course := range catalog {
		if names[course.ProviderID] == nil {
			names[course.ProviderID] = map[string]string{}
		}
		names[course.ProviderID][course.CourseID] = course.CourseName
	}
	for i, row := range rows {
		if assigned[row.ProviderID] == nil {
			assigned[row.ProviderID] = map[string]bool{}
		}
		assigned[row.ProviderID][row.CourseID] = true
		rows[i].CourseName = names[row.ProviderID][row.CourseID]
		if rows[i].CourseName == "" {
			rows[i].CourseName = "Course " + row.CourseID
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Platform != rows[j].Platform {
			return rows[i].Platform < rows[j].Platform
		}
		return rows[i].CourseID < rows[j].CourseID
	})
	for _, course := range catalog {
		if !assigned[course.ProviderID][course.CourseID] {
			available = append(available, course)
		}
	}
	writeData(w, http.StatusOK, map[string]any{"courses": rows, "available_courses": available})
	return nil
}

// availableCourse is a course approved at the resident's institution. It
// carries no launch URL or enrollment identifier: approval permits discovery,
// and launch still requires the resident's own verified enrollment and seat.
type availableCourse struct {
	ProviderID uint   `json:"provider_id"`
	Platform   string `json:"platform" gorm:"-"`
	CourseID   string `json:"course_id"`
	CourseName string `json:"course_name" gorm:"-"`
}

func (s *server) approvedCatalog(ctx context.Context, facilityID uint, active map[uint]platform) ([]availableCourse, error) {
	all := []availableCourse{}
	e := s.DB.WithContext(ctx).Table("lms_course_policies cp").Select("DISTINCT cp.provider_id,cp.course_id").
		Joins("JOIN lms_allocations al ON al.provider_id=cp.provider_id AND al.facility_id=cp.facility_id AND al.enabled").
		Joins("LEFT JOIN lms_subscriptions sub ON sub.id=al.subscription_id").
		Where("cp.facility_id=? AND cp.decision='approved' AND (al.starts_at IS NULL OR (al.starts_at<=now() AND al.ends_at>now())) AND (al.subscription_id IS NULL OR (sub.id IS NOT NULL AND (sub.starts_at IS NULL OR sub.starts_at<=now()) AND (sub.ends_at IS NULL OR sub.ends_at>now())))", facilityID).
		Order("cp.provider_id,cp.course_id").Scan(&all).Error
	if e != nil {
		return nil, e
	}
	courses := []availableCourse{}
	saved := []reportCourse{}
	listed := []platform{}
	for _, course := range all {
		p, ok := active[course.ProviderID]
		if !ok {
			continue
		}
		if len(listed) == 0 || listed[len(listed)-1].ID != p.ID {
			listed = append(listed, p)
		}
		course.Platform = p.Name
		courses = append(courses, course)
		saved = append(saved, reportCourse{ProviderID: course.ProviderID, ID: course.CourseID, Name: "Course " + course.CourseID})
	}
	names := map[uint]map[string]string{}
	for _, course := range s.courseNames(ctx, facilityID, listed, saved) {
		if names[course.ProviderID] == nil {
			names[course.ProviderID] = map[string]string{}
		}
		names[course.ProviderID][course.ID] = course.Name
	}
	for i, course := range courses {
		courses[i].CourseName = names[course.ProviderID][course.CourseID]
	}
	sort.SliceStable(courses, func(i, j int) bool {
		if courses[i].Platform != courses[j].Platform {
			return courses[i].Platform < courses[j].Platform
		}
		if courses[i].CourseName != courses[j].CourseName {
			return courses[i].CourseName < courses[j].CourseName
		}
		if courses[i].ProviderID != courses[j].ProviderID {
			return courses[i].ProviderID < courses[j].ProviderID
		}
		return courses[i].CourseID < courses[j].CourseID
	})
	return courses, nil
}

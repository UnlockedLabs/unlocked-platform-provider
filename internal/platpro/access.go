package platpro

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/providerplatforms"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
)

// lockScope serializes workflow changes for one platform at one institution.
// Every course-access change takes it, and every LMS change is recorded as a
// durable operation before it is attempted.
func lockScope(tx *gorm.DB, provider, facility uint) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", fmt.Sprintf("lms-access/%d/%d", provider, facility)).Error
}

// lockSubscriptions serializes subscription and allocation quantity changes.
func lockSubscriptions(tx *gorm.DB) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('lms-subscriptions',0))").Error
}

// restrictedPlatformTypes are the platform types whose connector applies
// resident restrictions. Their residents can't be enrolled or launch until the
// facility's restrictions are applied and verified: Kolibri's own defaults let
// a learner sign in with a username alone.
var restrictedPlatformTypes = map[providerplatforms.ProviderType]bool{
	providerplatforms.CanvasOSS:   true,
	providerplatforms.CanvasCloud: true,
	providerplatforms.Kolibri:     true,
}

// residentPolicyRole returns the verified restriction reference for the
// platform at the institution. A saved policy that isn't verified blocks
// enrollment and launch, and so does a missing one on a platform whose
// connector applies restrictions.
func residentPolicyRole(db *gorm.DB, provider, facility uint) (string, error) {
	var p residentPolicy
	e := db.Table("lms_resident_policies rp").Select("rp.*").Joins("JOIN lms_allocations al ON al.id=rp.allocation_id").Where("al.provider_id=? AND al.facility_id=?", provider, facility).Take(&p).Error
	if errors.Is(e, gorm.ErrRecordNotFound) {
		var t providerplatforms.ProviderType
		if err := db.Table("provider_platforms").Where("id=?", provider).Select("type").Scan(&t).Error; err != nil {
			return "", fail("Resident restrictions could not be checked")
		}
		if restrictedPlatformTypes[t] {
			return "", fail("Apply resident restrictions for this facility on Platform Setup before enrolling residents or opening courses")
		}
		return "", nil
	}
	if e != nil {
		return "", fail("Resident restrictions could not be checked")
	}
	if p.Status != "verified" {
		return "", fail("Central office must resolve resident feature restrictions before enrollment or launch")
	}
	return p.RoleID, nil
}

// decide records an approval or withdrawal. Withdrawal marks the course's
// assignments inactive and queues a suspension.
func decide(ctx context.Context, db *gorm.DB, provider, facility, actor uint, course, decision string) error {
	if decision != "approved" && decision != "withdrawn" {
		return fail("invalid decision")
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, provider, facility); e != nil {
			return e
		}
		var p coursePolicy
		e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).First(&p).Error
		if e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if e == nil && p.Decision == decision {
			return nil
		}
		p = coursePolicy{ProviderID: provider, FacilityID: facility, CourseID: course, Decision: decision, ActorID: actor, Revision: p.Revision + 1, UpdatedAt: time.Now()}
		if e = tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "course_id"}}, DoUpdates: clause.AssignmentColumns([]string{"decision", "actor_id", "revision", "updated_at"})}).Create(&p).Error; e != nil {
			return e
		}
		if e = tx.Create(&courseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, ActorID: actor, Action: decision}).Error; e != nil {
			return e
		}
		if decision == "withdrawn" {
			if e = tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=?", provider, facility, course).Update("desired", "inactive").Error; e != nil {
				return e
			}
			return enqueue(tx, p, actor, "suspend", 0)
		}
		return nil
	})
}

func enqueue(tx *gorm.DB, p coursePolicy, actor uint, action string, user uint) error {
	o := courseOperation{Key: fmt.Sprintf("%d/%d/%s/%d/%s/%d", p.ProviderID, p.FacilityID, p.CourseID, p.Revision, action, user), ProviderID: p.ProviderID, FacilityID: p.FacilityID, CourseID: p.CourseID, UserID: user, Action: action, Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "operation_key"}}, DoNothing: true}).Create(&o).Error
}

// resume queues reactivation of a resident's confirmed-suspended enrollment.
func resume(ctx context.Context, db *gorm.DB, provider, facility, actor, user uint, course string) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, provider, facility); e != nil {
			return e
		}
		if _, e := residentPolicyRole(tx, provider, facility); e != nil {
			return e
		}
		if problem, e := resumeSeatProblem(tx, provider, facility, user); e != nil {
			return e
		} else if problem != "" {
			return fail(problem)
		}
		var p coursePolicy
		if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("provider_id=? AND facility_id=? AND course_id=? AND decision='approved'", provider, facility, course).First(&p).Error; e != nil {
			return fail("course must be approved before resuming")
		}
		// A withdrawal from before the course was approved again still runs,
		// but skips residents whose access is wanted again, so it doesn't
		// hold up a resume; one from this approval's revision does.
		var pending int64
		if e := tx.Model(&courseOperation{}).Where("provider_id=? AND facility_id=? AND course_id=? AND action='suspend' AND status IN ? AND revision >= ?", provider, facility, course, []string{"pending", "running", "failed"}, p.Revision).Count(&pending).Error; e != nil {
			return e
		}
		if pending > 0 {
			return fail("Complete the pending suspension and resolve mapping failures before resuming")
		}
		var count int64
		if e := tx.Model(&resident{}).Where("id=? AND facility_id=? AND role='student'", user, facility).Count(&count).Error; e != nil {
			return e
		}
		if count != 1 {
			return fail("resident is outside facility")
		}
		if e := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=? AND observed='inactive'", provider, facility, course, user).Count(&count).Error; e != nil {
			return e
		}
		if count == 0 {
			return fail("no confirmed suspended enrollment for this resident")
		}
		if e := tx.Model(&courseAssignment{}).Where("provider_id=? AND facility_id=? AND course_id=? AND user_id=?", provider, facility, course, user).Update("desired", "active").Error; e != nil {
			return e
		}
		if e := tx.Create(&courseEvent{ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, ActorID: actor, Action: "resume_requested"}).Error; e != nil {
			return e
		}
		// A resume after a later suspension needs a fresh durable request.
		o := courseOperation{Key: fmt.Sprintf("resume/%d/%d", user, time.Now().UnixNano()), ProviderID: provider, FacilityID: facility, CourseID: course, UserID: user, Action: "resume", Revision: p.Revision, ActorID: actor, Status: "pending", NextAt: time.Now()}
		return tx.Create(&o).Error
	})
}

func retry(ctx context.Context, db *gorm.DB, provider, facility, actor, id uint) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var o courseOperation
		if tx.Where("id=? AND provider_id=? AND facility_id=? AND status='failed'", id, provider, facility).First(&o).Error != nil {
			return fail("Failed operation not found in this facility")
		}
		if e := tx.Create(&courseEvent{ProviderID: provider, FacilityID: facility, CourseID: o.CourseID, UserID: o.UserID, ActorID: actor, Action: "operation_retry"}).Error; e != nil {
			return e
		}
		// Only while still failed: the worker may have claimed it since.
		r := tx.Model(&courseOperation{}).Where("id=? AND status='failed'", o.ID).Updates(map[string]any{"status": "pending", "attempts": 0, "next_at": time.Now(), "actor_id": actor})
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected == 0 {
			return fail("This operation is already being retried")
		}
		return nil
	})
}

type courseReview struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Decision   string `json:"decision"`
	Revision   int    `json:"revision"`
	Affected   int    `json:"affected"`
	Unresolved int    `json:"unresolved"`
}

// review is what enabling enforcement would do. Token is a digest of every
// input, so enable can refuse a review that is no longer current.
type review struct {
	Enrollments map[string][]providers.Enrollment `json:"-"`
	Courses     []courseReview                    `json:"courses"`
	Token       string                            `json:"token"`
	Affected    int                               `json:"affected"`
	Unresolved  int                               `json:"unresolved"`
}

// buildReview must be given the facility's connector options
// (facilityOptions).
func buildReview(ctx context.Context, db *gorm.DB, p platform, c providers.Connector, facility uint, courses []providers.Course, options providers.ProviderOptions) (review, error) {
	out := review{Courses: []courseReview{}, Enrollments: map[string][]providers.Enrollment{}}
	mapping, e := mappings(db, p.ID)
	if e != nil {
		return out, e
	}
	courses = append([]providers.Course{}, courses...)
	sort.Slice(courses, func(i, j int) bool { return courses[i].ID < courses[j].ID })
	digest := []any{p.ID, facility}
	for _, course := range courses {
		var policy coursePolicy
		if e := db.Where("provider_id=? AND facility_id=? AND course_id=?", p.ID, facility, course.ID).First(&policy).Error; e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return out, e
		}
		decision := policy.Decision
		if decision == "" {
			decision = "not_reviewed"
		}
		row := courseReview{ID: course.ID, Name: course.Name, Decision: decision, Revision: policy.Revision}
		list, e := c.ListEnrollments(ctx, providers.EnrollmentQuery{CourseID: course.ID, Options: options})
		if e != nil {
			return out, providerFailed(providers.OpListEnrollments, e, "Course enrollments could not be verified")
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		out.Enrollments[course.ID] = list
		for _, enrollment := range list {
			if enrollment.State != "active" && enrollment.State != "invited" {
				continue
			}
			m := mapping[enrollment.StudentID]
			if len(m) != 1 {
				row.Unresolved++
			} else if m[0].FacilityID == facility && decision != "approved" {
				row.Affected++
			}
			digest = append(digest, []any{course.ID, enrollment.ID, enrollment.StudentID, enrollment.State, m})
		}
		out.Courses = append(out.Courses, row)
		out.Affected += row.Affected
		out.Unresolved += row.Unresolved
		digest = append(digest, []any{course.ID, decision, policy.Revision})
	}
	raw, _ := json.Marshal(digest)
	sum := sha256.Sum256(raw)
	out.Token = hex.EncodeToString(sum[:])
	return out, nil
}

// enable turns on enforcement: unreviewed courses are withdrawn and
// suspended, and the reviewed enrollments of approved courses are recorded.
func enable(ctx context.Context, db *gorm.DB, p platform, facility, actor uint, rv review) error {
	if rv.Unresolved > 0 {
		return fail("resolve unmapped or ambiguous LMS enrollments before enabling enforcement")
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockScope(tx, p.ID, facility); e != nil {
			return e
		}
		var settingBefore courseSetting
		if e := tx.Where("provider_id=? AND facility_id=?", p.ID, facility).First(&settingBefore).Error; e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
			return e
		}
		if settingBefore.Enabled {
			return fail("Enforcement is already enabled")
		}
		for _, c := range rv.Courses {
			var current coursePolicy
			if e := tx.Where("provider_id=? AND facility_id=? AND course_id=?", p.ID, facility, c.ID).First(&current).Error; e != nil && !errors.Is(e, gorm.ErrRecordNotFound) {
				return e
			}
			if current.Revision != c.Revision {
				return fail("approvals changed; review again")
			}
			if c.Decision != "approved" {
				current = coursePolicy{ProviderID: p.ID, FacilityID: facility, CourseID: c.ID, Decision: "withdrawn", Revision: current.Revision + 1, ActorID: actor, UpdatedAt: time.Now()}
				if e := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "course_id"}}, DoUpdates: clause.AssignmentColumns([]string{"decision", "revision", "actor_id", "updated_at"})}).Create(&current).Error; e != nil {
					return e
				}
				if e := enqueue(tx, current, actor, "suspend", 0); e != nil {
					return e
				}
			}
		}
		mapping, e := mappings(tx, p.ID)
		if e != nil {
			return e
		}
		for _, c := range rv.Courses {
			if c.Decision != "approved" {
				continue
			}
			for _, enrollment := range rv.Enrollments[c.ID] {
				m := mapping[enrollment.StudentID]
				if len(m) != 1 || m[0].FacilityID != facility {
					continue
				}
				desired := "inactive"
				if enrollment.State == "active" {
					desired = "active"
				}
				a := courseAssignment{ProviderID: p.ID, FacilityID: facility, CourseID: c.ID, UserID: m[0].UserID, EnrollmentID: enrollment.ID, Desired: desired, Observed: enrollment.State, UpdatedAt: time.Now()}
				if e := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}, {Name: "enrollment_id"}}, DoNothing: true}).Create(&a).Error; e != nil {
					return e
				}
			}
		}
		setting := courseSetting{ProviderID: p.ID, FacilityID: facility, Enabled: true, ActorID: actor, UpdatedAt: time.Now()}
		if e := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "provider_id"}, {Name: "facility_id"}}, DoUpdates: clause.AssignmentColumns([]string{"enabled", "actor_id", "updated_at"})}).Create(&setting).Error; e != nil {
			return e
		}
		return tx.Create(&courseEvent{ProviderID: p.ID, FacilityID: facility, ActorID: actor, Action: "enforcement_enabled"}).Error
	})
}

// resumeSeatProblem is why the resident can't have access resumed on their
// seat, or "" when they can: a platform with seat allocations needs the
// resident's active seat, on an enabled allocation, within the allocation's
// and its agreement's terms. Resuming and the worker's resume both use it.
func resumeSeatProblem(db *gorm.DB, provider, facility, user uint) (string, error) {
	var allocations int64
	if e := db.Table("lms_allocations").Where("provider_id=? AND facility_id=?", provider, facility).Count(&allocations).Error; e != nil {
		return "", e
	}
	if allocations == 0 {
		return "", nil
	}
	seats := func() *gorm.DB {
		return db.Table("lms_seat_assignments ss").Joins("JOIN lms_allocations a ON a.id=ss.allocation_id").
			Where("a.provider_id=? AND a.facility_id=? AND a.enabled AND ss.user_id=? AND ss.status='active'", provider, facility, user)
	}
	var active int64
	if e := seats().Count(&active).Error; e != nil {
		return "", e
	}
	if active != 1 {
		return "This resident has no active seat. Enroll them in the course again instead.", nil
	}
	now := time.Now()
	var current int64
	if e := seats().Where("a.starts_at IS NULL OR (a.starts_at<=? AND a.ends_at>?)", now, now).
		Joins("LEFT JOIN lms_subscriptions sub ON sub.id=a.subscription_id").
		Where("a.subscription_id IS NULL OR (sub.id IS NOT NULL AND (sub.starts_at IS NULL OR sub.starts_at<=?) AND (sub.ends_at IS NULL OR sub.ends_at>?))", now, now).
		Count(&current).Error; e != nil {
		return "", e
	}
	if current != 1 {
		return "The resident's seat is outside its license or agreement term, so access can't be resumed.", nil
	}
	return "", nil
}

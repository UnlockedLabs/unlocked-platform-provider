// Package models holds the service's tables as Go types: its own tables and
// Provider Platforms' in the provider schema, and the rows of core's users
// and facilities it reads.
package models

import (
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
)

// Resident is a row of core's users table, which the provider role may only
// SELECT. gorm.DeletedAt keeps core's soft-delete filter, and JSON names match
// core's models.User so pages that listed residents from core read these.
type Resident struct {
	ID            uint           `json:"id" gorm:"primaryKey"`
	Username      string         `json:"username"`
	NameFirst     string         `json:"name_first"`
	NameLast      string         `json:"name_last"`
	Role          users.Role     `json:"role"`
	KratosID      *string        `json:"-"`
	FacilityID    uint           `json:"facility_id"`
	DocID         *string        `json:"doc_id"`
	DeactivatedAt *time.Time     `json:"deactivated_at,omitempty"`
	DeletedAt     gorm.DeletedAt `json:"-"`
}

func (Resident) TableName() string { return "public.users" }

type Facility struct {
	ID        uint           `json:"id" gorm:"primaryKey"`
	Name      string         `json:"name"`
	Timezone  string         `json:"timezone"`
	DeletedAt gorm.DeletedAt `json:"-"`
}

func (Facility) TableName() string { return "public.facilities" }

type Allocation struct {
	SubscriptionID *uint     `json:"subscription_id"`
	ID             uint      `json:"id"`
	ProviderID     uint      `json:"provider_id"`
	FacilityID     uint      `json:"facility_id"`
	Quantity       int       `json:"quantity"`
	Policy         string    `json:"policy"`
	StartsAt       *Date     `json:"starts_at"`
	EndsAt         *Date     `json:"ends_at"`
	Enabled        bool      `json:"enabled"`
	ActorID        uint      `json:"-"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (Allocation) TableName() string { return "platform_allocations" }

type Seat struct {
	ID           uint
	AllocationID uint
	UserID       uint
	Status       string
	ActorID      uint
	UpdatedAt    time.Time
	// EndAttempts, EndRetryAt and EndError are ending access's failures
	// since it last succeeded: how many, when the sweep tries again, and
	// the last one's message for staff.
	EndAttempts int
	EndRetryAt  *time.Time
	EndError    string
}

func (Seat) TableName() string { return "platform_seat_assignments" }

type EnrollmentRequest struct {
	ID           uint      `json:"id"`
	ProviderID   uint      `json:"provider_id"`
	FacilityID   uint      `json:"facility_id"`
	UserID       uint      `json:"user_id"`
	CourseID     string    `json:"course_id"`
	ActorID      uint      `json:"-"`
	Status       string    `json:"status"`
	Message      string    `json:"message"`
	EnrollmentID string    `json:"enrollment_id"`
	UpdatedAt    time.Time `json:"updated_at"`
	CreatedAt    time.Time `json:"created_at"`
}

func (EnrollmentRequest) TableName() string { return "platform_enrollment_requests" }

type Subscription struct {
	ID                 uint      `json:"id"`
	ProviderID         uint      `json:"provider_id"`
	CustomerReference  string    `json:"customer_reference"`
	ContractReference  string    `json:"contract_reference"`
	Product            string    `json:"product"`
	Quantity           int       `json:"quantity"`
	Policy             string    `json:"policy"`
	StartsAt           *Date     `json:"starts_at"`
	EndsAt             *Date     `json:"ends_at"`
	RenewalOn          *Date     `json:"renewal_on"`
	RenewalNotes       string    `json:"renewal_notes"`
	CountingRules      string    `json:"counting_rules"`
	ReassignmentRules  string    `json:"reassignment_rules"`
	EvidenceReference  string    `json:"evidence_reference"`
	VerifiedOn         *Date     `json:"verified_on"`
	VendorConfirmed    bool      `json:"vendor_confirmed"`
	VerifiedBy         *uint     `json:"verified_by"`
	ActorID            uint      `json:"updated_by"`
	UpdatedAt          time.Time `json:"updated_at"`
	CoveredFacilityIDs []uint    `json:"covered_facility_ids" gorm:"-"`
	Allocated          int64     `json:"allocated" gorm:"-"`
}

func (Subscription) TableName() string { return "platform_subscriptions" }

type SubscriptionFacility struct {
	SubscriptionID uint `gorm:"primaryKey"`
	FacilityID     uint `gorm:"primaryKey"`
}

func (SubscriptionFacility) TableName() string { return "platform_subscription_facilities" }

type LaunchConfig struct {
	ProviderID   uint      `json:"provider_id" gorm:"primaryKey"`
	PublicOrigin string    `json:"public_origin"`
	ActorID      uint      `json:"-"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (LaunchConfig) TableName() string { return "platform_launch_configs" }

// ResidentPolicy is the resident feature restrictions for one allocation.
// RoleID holds the provider's reference for the applied restrictions
// (RestrictionResult.Reference); enrollments pass it to the connector.
type ResidentPolicy struct {
	AllocationID   uint       `json:"allocation_id" gorm:"primaryKey"`
	Discussions    string     `json:"discussions"`
	Messaging      bool       `json:"messaging"`
	Roster         bool       `json:"roster"`
	Collaborations bool       `json:"collaborations"`
	Conferences    bool       `json:"conferences"`
	Revision       uint       `json:"revision"`
	RoleID         string     `json:"role_id"`
	Status         string     `json:"status"`
	Message        string     `json:"message"`
	ActorID        uint       `json:"-"`
	UpdatedAt      time.Time  `json:"updated_at"`
	VerifiedAt     *time.Time `json:"verified_at"`
}

func (ResidentPolicy) TableName() string { return "platform_resident_policies" }

type CoursePolicy struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	ProviderID uint      `json:"provider_id"`
	FacilityID uint      `json:"facility_id"`
	CourseID   string    `json:"course_id"`
	Decision   string    `json:"decision"`
	Revision   int       `json:"revision"`
	ActorID    uint      `json:"actor_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (CoursePolicy) TableName() string { return "platform_course_policies" }

type CourseSetting struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	ProviderID uint      `json:"provider_id"`
	FacilityID uint      `json:"facility_id"`
	Enabled    bool      `json:"enabled"`
	ActorID    uint      `json:"actor_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (CourseSetting) TableName() string { return "platform_course_settings" }

type CourseAssignment struct {
	ID           uint      `json:"id" gorm:"primaryKey"`
	ProviderID   uint      `json:"provider_id"`
	FacilityID   uint      `json:"facility_id"`
	CourseID     string    `json:"course_id"`
	UserID       uint      `json:"user_id"`
	EnrollmentID string    `json:"enrollment_id"`
	Desired      string    `json:"desired"`
	Observed     string    `json:"observed"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (CourseAssignment) TableName() string { return "platform_course_assignments" }

// CourseAssignmentView is an assignment with the resident's name and
// whether they hold an active seat, for the course access page.
type CourseAssignmentView struct {
	CourseAssignmentFields
	ResidentName string `json:"resident_name"`
	HasSeat      bool   `json:"has_seat"`
}

// CourseAssignmentFields is CourseAssignment's columns: gorm fills an
// embedded struct only when its type name is exported.
type CourseAssignmentFields CourseAssignment

type CourseOperation struct {
	ID         uint   `json:"id" gorm:"primaryKey"`
	Key        string `json:"-" gorm:"column:operation_key"`
	ProviderID uint   `json:"provider_id"`
	FacilityID uint   `json:"facility_id"`
	CourseID   string `json:"course_id"`
	UserID     uint   `json:"user_id"`
	Action     string `json:"action"`
	Revision   int    `json:"revision"`
	ActorID    uint   `json:"actor_id"`
	Status     string `json:"status"`
	Attempts   int    `json:"attempts"`
	Message    string `json:"message"`
	Unresolved int    `json:"unresolved"`
	// Recheck marks a withdrawn course's suspension the sweep queued again.
	Recheck   bool      `json:"-"`
	NextAt    time.Time `json:"next_at"`
	UpdatedAt time.Time `json:"updated_at"`
	CreatedAt time.Time `json:"created_at"`
}

func (CourseOperation) TableName() string { return "platform_course_operations" }

type CourseEvent struct {
	ID         uint `gorm:"primaryKey"`
	ProviderID uint
	FacilityID uint
	CourseID   string
	UserID     uint
	ActorID    uint
	Action     string
	CreatedAt  time.Time
}

func (CourseEvent) TableName() string { return "platform_course_events" }

// UserMapping links a resident to their account at a platform: a row of
// provider_user_mappings, with Provider Platforms' columns.
type UserMapping struct {
	ID                           uint
	CreatedAt                    time.Time
	UpdatedAt                    time.Time
	DeletedAt                    gorm.DeletedAt
	UserID                       uint
	ProviderPlatformID           uint
	ExternalUserID               string
	ExternalUsername             string
	AuthenticationProviderStatus string `gorm:"default:none"`
	ExternalLoginID              *string
	CreateUserID                 *uint
	UpdateUserID                 *uint
}

func (UserMapping) TableName() string { return "provider_user_mappings" }

// ResidentMapping is a resident's linked account at a platform, with the
// facility core has them at.
type ResidentMapping struct {
	ExternalUserID string
	UserID         uint
	FacilityID     uint
}

// DepartedSeat is an open seat of a resident core has soft-deleted or moved
// away from the seat's facility.
type DepartedSeat struct {
	ProviderID, FacilityID, UserID uint
	Deleted                        bool
}

// AllocationFields is Allocation's columns: gorm fills an embedded struct
// only when its type name is exported.
type AllocationFields Allocation

// AllocationUse is an allocation with how many of its seats aren't
// released, for the institution page.
type AllocationUse struct {
	AllocationFields `gorm:"embedded"`
	Used             int `json:"used"`
}

// SeatView is a resident's seat on a platform, for the institution page.
type SeatView struct {
	UserID     uint       `json:"user_id"`
	ProviderID uint       `json:"provider_id"`
	Status     string     `json:"status"`
	EndError   string     `json:"end_error"`
	EndRetryAt *time.Time `json:"end_retry_at"`
}

// ActiveEnrollment is a course a resident is meant to have, for the
// institution page.
type ActiveEnrollment struct {
	ProviderID uint   `json:"provider_id"`
	UserID     uint   `json:"user_id"`
	CourseID   string `json:"course_id"`
}

// ResidentCourse is a course on a resident's My Learning: LaunchReady when
// the platform has launch settings and the resident an account there.
type ResidentCourse struct {
	ProviderID   uint
	CourseID     string
	EnrollmentID string
	LaunchReady  bool
	Term
}

// ApprovedCourse is a course approved at an institution on an enabled
// allocation.
type ApprovedCourse struct {
	ProviderID uint
	CourseID   string
	Term
}

// Term is the term of the allocation access comes through and the dates of
// its agreement, if it has one, which decide whether the access is current
// on a day (rules.TermOpen).
type Term struct {
	AllocationStarts, AllocationEnds     *Date
	SubscriptionID                       *uint
	SubscriptionFound                    bool
	SubscriptionStarts, SubscriptionEnds *Date
}

// NonResidentAccount is a platform account staff marked as not a resident's,
// such as a vendor's test student. ExternalUserID is keyed as account links
// compare. FacilityID is where it was marked.
type NonResidentAccount struct {
	ProviderID     uint      `json:"provider_id"`
	ExternalUserID string    `json:"external_user_id"`
	FacilityID     uint      `json:"facility_id"`
	ActorID        uint      `json:"actor_id"`
	CreatedAt      time.Time `json:"created_at"`
}

func (NonResidentAccount) TableName() string { return "platform_non_resident_accounts" }

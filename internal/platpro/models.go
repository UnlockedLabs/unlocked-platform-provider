package platpro

import (
	"time"

	"github.com/UnlockedLabs/unlocked-contracts/users"
	"gorm.io/gorm"
)

// Core's tables, read only. The provider role may SELECT them and nothing else.
// gorm.DeletedAt keeps core's soft-delete filter on every query, as core's
// models.User and models.Facility do.

// resident is a row of core's users table. JSON names match core's models.User
// so pages that listed residents from core read these unchanged.
type resident struct {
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

func (resident) TableName() string { return "public.users" }

type facility struct {
	ID        uint           `json:"id" gorm:"primaryKey"`
	Name      string         `json:"name"`
	DeletedAt gorm.DeletedAt `json:"-"`
}

func (facility) TableName() string { return "public.facilities" }

// The workflow's own tables, in the provider schema.

type allocation struct {
	SubscriptionID *uint      `json:"subscription_id"`
	ID             uint       `json:"id"`
	ProviderID     uint       `json:"provider_id"`
	FacilityID     uint       `json:"facility_id"`
	Quantity       int        `json:"quantity"`
	Policy         string     `json:"policy"`
	StartsAt       *time.Time `json:"starts_at"`
	EndsAt         *time.Time `json:"ends_at"`
	Enabled        bool       `json:"enabled"`
	ActorID        uint       `json:"-"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func (allocation) TableName() string { return "lms_allocations" }

type seat struct {
	ID           uint
	AllocationID uint
	UserID       uint
	Status       string
	ActorID      uint
	UpdatedAt    time.Time
}

func (seat) TableName() string { return "lms_seat_assignments" }

type enrollmentRequest struct {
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

func (enrollmentRequest) TableName() string { return "lms_enrollment_requests" }

type subscription struct {
	ID                 uint       `json:"id"`
	ProviderID         uint       `json:"provider_id"`
	CustomerReference  string     `json:"customer_reference"`
	ContractReference  string     `json:"contract_reference"`
	Product            string     `json:"product"`
	Quantity           int        `json:"quantity"`
	Policy             string     `json:"policy"`
	StartsAt           *time.Time `json:"starts_at"`
	EndsAt             *time.Time `json:"ends_at"`
	RenewalOn          *time.Time `json:"renewal_on"`
	RenewalNotes       string     `json:"renewal_notes"`
	CountingRules      string     `json:"counting_rules"`
	ReassignmentRules  string     `json:"reassignment_rules"`
	EvidenceReference  string     `json:"evidence_reference"`
	VerifiedOn         *time.Time `json:"verified_on"`
	VendorConfirmed    bool       `json:"vendor_confirmed"`
	VerifiedBy         *uint      `json:"verified_by"`
	ActorID            uint       `json:"updated_by"`
	UpdatedAt          time.Time  `json:"updated_at"`
	CoveredFacilityIDs []uint     `json:"covered_facility_ids" gorm:"-"`
	Allocated          int64      `json:"allocated" gorm:"-"`
}

func (subscription) TableName() string { return "lms_subscriptions" }

type subscriptionFacility struct {
	SubscriptionID uint `gorm:"primaryKey"`
	FacilityID     uint `gorm:"primaryKey"`
}

func (subscriptionFacility) TableName() string { return "lms_subscription_facilities" }

type launchConfig struct {
	ProviderID   uint      `json:"provider_id" gorm:"primaryKey"`
	PublicOrigin string    `json:"public_origin"`
	ActorID      uint      `json:"-"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (launchConfig) TableName() string { return "lms_launch_configs" }

// residentPolicy is the resident feature restrictions for one allocation.
// RoleID holds the provider's reference for the applied restrictions
// (RestrictionResult.Reference); enrollments pass it to the connector.
type residentPolicy struct {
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

func (residentPolicy) TableName() string { return "lms_resident_policies" }

type coursePolicy struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	ProviderID uint      `json:"provider_id"`
	FacilityID uint      `json:"facility_id"`
	CourseID   string    `json:"course_id"`
	Decision   string    `json:"decision"`
	Revision   int       `json:"revision"`
	ActorID    uint      `json:"actor_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (coursePolicy) TableName() string { return "lms_course_policies" }

type courseSetting struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	ProviderID uint      `json:"provider_id"`
	FacilityID uint      `json:"facility_id"`
	Enabled    bool      `json:"enabled"`
	ActorID    uint      `json:"actor_id"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (courseSetting) TableName() string { return "lms_course_settings" }

type courseAssignment struct {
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

func (courseAssignment) TableName() string { return "lms_course_assignments" }

type courseOperation struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	Key        string    `json:"-" gorm:"column:operation_key"`
	ProviderID uint      `json:"provider_id"`
	FacilityID uint      `json:"facility_id"`
	CourseID   string    `json:"course_id"`
	UserID     uint      `json:"user_id"`
	Action     string    `json:"action"`
	Revision   int       `json:"revision"`
	ActorID    uint      `json:"actor_id"`
	Status     string    `json:"status"`
	Attempts   int       `json:"attempts"`
	Message    string    `json:"message"`
	Unresolved int       `json:"unresolved"`
	NextAt     time.Time `json:"next_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	CreatedAt  time.Time `json:"created_at"`
}

func (courseOperation) TableName() string { return "lms_course_operations" }

type courseEvent struct {
	ID         uint `gorm:"primaryKey"`
	ProviderID uint
	FacilityID uint
	CourseID   string
	UserID     uint
	ActorID    uint
	Action     string
	CreatedAt  time.Time
}

func (courseEvent) TableName() string { return "lms_course_events" }

// userMapping links a resident to their account at a platform: a row of
// provider_user_mappings, with Provider Platforms' columns.
type userMapping struct {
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

func (userMapping) TableName() string { return "provider_user_mappings" }

// authStatusOpenIDConnect is Provider Platforms' authentication_provider_status
// for a login that signs in through UnlockEd's OpenID Connect provider; links
// without one keep the column's default, "none".
const authStatusOpenIDConnect = "openid_connect"

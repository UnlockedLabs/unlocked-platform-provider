package providers

import "time"

// ProviderOptions carries vendor-specific configuration identifiers (for example
// a tenant, role, sign-in configuration or browser address), interpreted only by
// the provider package that defines them. Options never carry credentials.
type ProviderOptions map[string]string

type SetupRequest struct {
	Options ProviderOptions `json:"options,omitempty"`
}

type StudentQuery struct {
	ExternalID string          `json:"external_id,omitempty"`
	Options    ProviderOptions `json:"options,omitempty"`
}

// StudentRequest creates a provider account. ExternalID is UnlockEd's stable
// identifier for the student, stored in the provider where it supports one.
// UserNumber is the student's UnlockEd user number, for providers whose
// usernames can't hold UnlockEd usernames.
type StudentRequest struct {
	ExternalID  string          `json:"external_id"`
	UserNumber  string          `json:"user_number,omitempty"`
	DisplayName string          `json:"display_name,omitempty"`
	Username    string          `json:"username,omitempty"`
	FirstName   string          `json:"first_name,omitempty"`
	LastName    string          `json:"last_name,omitempty"`
	Email       string          `json:"email,omitempty"`
	Options     ProviderOptions `json:"options,omitempty"`
}

type StudentRef struct {
	StudentID string          `json:"student_id"`
	Options   ProviderOptions `json:"options,omitempty"`
}

type CourseQuery struct {
	Options ProviderOptions `json:"options,omitempty"`
}

type EnrollmentQuery struct {
	CourseID string          `json:"course_id"`
	Options  ProviderOptions `json:"options,omitempty"`
}

type EnrollmentRequest struct {
	StudentID string          `json:"student_id"`
	CourseID  string          `json:"course_id"`
	Options   ProviderOptions `json:"options,omitempty"`
}

// EnrollmentStateRequest State is "active" or "inactive". Providers map these
// to their own states and must reject transitions they cannot perform.
type EnrollmentStateRequest struct {
	StudentID    string          `json:"student_id"`
	CourseID     string          `json:"course_id"`
	EnrollmentID string          `json:"enrollment_id"`
	State        string          `json:"state"`
	Options      ProviderOptions `json:"options,omitempty"`
}

type SeatQuery struct {
	ProductID string          `json:"product_id,omitempty"`
	Options   ProviderOptions `json:"options,omitempty"`
}

type SeatRequest struct {
	StudentID string          `json:"student_id"`
	ProductID string          `json:"product_id,omitempty"`
	SeatID    string          `json:"seat_id,omitempty"`
	Options   ProviderOptions `json:"options,omitempty"`
}

type Seat struct {
	ID        string `json:"id"`
	ProductID string `json:"product_id,omitempty"`
	StudentID string `json:"student_id,omitempty"`
	State     string `json:"state"`
}

type LaunchRequest struct {
	StudentID string          `json:"student_id"`
	CourseID  string          `json:"course_id"`
	Options   ProviderOptions `json:"options,omitempty"`
}

// A launch URL is not proof that a browser session has been authenticated.
type LaunchResult struct {
	URL       string     `json:"url"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type LearningRecordQuery struct {
	StudentID string          `json:"student_id"`
	CourseID  string          `json:"course_id,omitempty"`
	Options   ProviderOptions `json:"options,omitempty"`
}

// Optional values distinguish absent measurements from measured zero. Counts and
// percentages are independent; adapters must not invent conversions.
type LearningProgress struct {
	Available bool     `json:"available"`
	Completed *int     `json:"completed,omitempty"`
	Total     *int     `json:"total,omitempty"`
	Percent   *float64 `json:"percent,omitempty"`
	Status    string   `json:"status,omitempty"`
}

type Grade struct {
	ID           string   `json:"id"`
	StudentID    string   `json:"student_id"`
	CourseID     string   `json:"course_id"`
	ActivityID   string   `json:"activity_id,omitempty"`
	DisplayValue string   `json:"display_value,omitempty"`
	Score        *float64 `json:"score,omitempty"`
	Maximum      *float64 `json:"maximum,omitempty"`
}

type Certificate struct {
	ID              string     `json:"id"`
	StudentID       string     `json:"student_id"`
	CourseID        string     `json:"course_id,omitempty"`
	Name            string     `json:"name"`
	VerificationURL string     `json:"verification_url,omitempty"`
	IssuedAt        *time.Time `json:"issued_at,omitempty"`
}

type CertificateRequest struct {
	StudentID     string          `json:"student_id"`
	CourseID      string          `json:"course_id,omitempty"`
	CertificateID string          `json:"certificate_id"`
	Options       ProviderOptions `json:"options,omitempty"`
}

// CertificateDocument Data is base64-encoded in JSON.
type CertificateDocument struct {
	Filename  string `json:"filename"`
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

// RestrictionRequest applies resident restrictions to a scope UnlockEd manages,
// such as an institution's seat allocation. Restrictions maps a feature name
// chosen by UnlockEd to a requested level (for example "off", "read_only",
// "on"). Each provider documents the names and levels it can enforce.
type RestrictionRequest struct {
	ScopeID      string            `json:"scope_id"`
	Restrictions map[string]string `json:"restrictions"`
	Options      ProviderOptions   `json:"options,omitempty"`
}

// RestrictionResult reports what was enforced. Every requested name appears in
// Enforced or Unsupported; nothing is silently ignored. Verified is true only
// when the provider's resulting settings were read back and matched. Reference
// identifies the provider-side object that carries the restrictions, if any.
type RestrictionResult struct {
	Reference   string   `json:"reference,omitempty"`
	Enforced    []string `json:"enforced"`
	Unsupported []string `json:"unsupported"`
	Verified    bool     `json:"verified"`
}

// OperationResult Confirmed is true only when the provider confirmed the change.
type OperationResult struct {
	Confirmed bool `json:"confirmed"`
}

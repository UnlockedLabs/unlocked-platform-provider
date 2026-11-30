package providers

// Shared result projections. IDs are opaque provider identifiers; callers must
// not parse them or assume they are numeric.

type Course struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Enrollment struct {
	ID        string `json:"id"`
	StudentID string `json:"student_id"`
	CourseID  string `json:"course_id"`
	State     string `json:"state"`
}

// ProvisionedUser identifies an account created in the provider. LoginID is the
// provider's sign-in identifier when it differs from ID.
type ProvisionedUser struct {
	ID      string `json:"id"`
	LoginID string `json:"login_id,omitempty"`
}

// SetupCheck Status is one of pass, fail, not_tested or manual.
type SetupCheck struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// User is a read-only provider account projection. Listing a user does not
// authorize linking it to an UnlockEd identity.
type User struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Active    bool   `json:"active"`
}

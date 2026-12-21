package providers

type Course struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Enrollment struct {
	ID        string `json:"id"`
	StudentID string `json:"student_id"`
	CourseID  string `json:"course_id"`
	State     string `json:"state"`
	// StudentName is the account's name at the platform, where its listing
	// gives one, so staff can tell unmatched accounts apart.
	StudentName string `json:"student_name,omitempty"`
}

// ProvisionedUser is an account created in the provider. LoginID is its
// sign-in identifier when that differs from ID.
type ProvisionedUser struct {
	ID      string `json:"id"`
	LoginID string `json:"login_id,omitempty"`
}

type SetupCheck struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// User is a provider account. Listing a user doesn't authorize linking it to
// an UnlockEd identity.
type User struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Active    bool   `json:"active"`
}

package providers

// Descriptor is discovery metadata for a registered provider. Operations is
// what its adapter implements, not proof that a connection is authorized.
type Descriptor struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Status     string      `json:"status"`
	Operations []Operation `json:"operations"`
}

const (
	StatusAvailable  = "available"
	StatusNotEnabled = "not_enabled"
)

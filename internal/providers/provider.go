package providers

// Descriptor is static discovery metadata for one registered provider.
// Operations lists the operations its adapter implements; it is not a vendor
// promise and not proof that a given connection is authorized. Callers must
// still check the adapter's SupportedOperations and handle operation errors.
type Descriptor struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Status     string      `json:"status"`
	Operations []Operation `json:"operations"`
}

// Provider statuses.
const (
	StatusAvailable  = "available"
	StatusNotEnabled = "not_enabled"
)

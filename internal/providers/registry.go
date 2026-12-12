package providers

import (
	"errors"
	"net/http"
)

// Connection is one request's provider connection. Only the provider package
// interprets its fields, and this service never persists the credentials.
type Connection struct{ BaseURL, AccessKey, AccountID string }

// Factory opens an adapter for one connection. All provider HTTP traffic must
// use the shared transport it's given.
type Factory func(Connection, http.RoundTripper) (Connector, error)

// Registration is one provider. Without a Factory it is listed but can't be
// invoked.
type Registration struct {
	Descriptor Descriptor
	Aliases    []string
	Open       Factory
}

type Registry struct {
	entries []Registration
	names   map[string]int
}

func NewRegistry(entries ...Registration) (*Registry, error) {
	r := &Registry{names: map[string]int{}}
	for _, entry := range entries {
		if entry.Descriptor.ID == "" {
			return nil, errors.New("empty provider ID")
		}
		entry.Aliases = append([]string(nil), entry.Aliases...)
		entry.Descriptor.Operations = append([]Operation(nil), entry.Descriptor.Operations...)
		for _, name := range append([]string{entry.Descriptor.ID}, entry.Aliases...) {
			if name == "" {
				return nil, errors.New("empty provider alias")
			}
			if _, exists := r.names[name]; exists {
				return nil, errors.New("duplicate provider registration")
			}
			r.names[name] = len(r.entries)
		}
		r.entries = append(r.entries, entry)
	}
	return r, nil
}

func (r *Registry) Descriptors() []Descriptor {
	out := make([]Descriptor, 0, len(r.entries))
	for _, e := range r.entries {
		d := e.Descriptor
		d.Operations = append([]Operation{}, d.Operations...)
		out = append(out, d)
	}
	return out
}

func (r *Registry) Factory(name string) (Factory, bool) {
	i, ok := r.names[name]
	if !ok {
		return nil, false
	}
	f := r.entries[i].Open
	return f, f != nil
}

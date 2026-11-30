package httpapi

import (
	"unlocked-platform-provider/internal/providers"
	"unlocked-platform-provider/internal/providers/canvas"
	"unlocked-platform-provider/internal/providers/essentialed"
	"unlocked-platform-provider/internal/providers/kolibri"
)

// Composition root: provider packages register here, outside the authentication
// and operation handlers. Callers may inject another registry through
// Options.Registry.
//
// Aliases are UnlockEd's provider platform types, so a platform record's type
// finds its connector.
func DefaultRegistry() *providers.Registry {
	r, err := providers.NewRegistry(
		providers.Registration{Descriptor: canvas.Descriptor(), Aliases: []string{"canvas_oss", "canvas_cloud"}, Open: canvas.Open},
		providers.Registration{Descriptor: essentialed.Descriptor(), Open: essentialed.Open},
		providers.Registration{Descriptor: kolibri.Descriptor(), Open: kolibri.Open},
	)
	if err != nil {
		panic(err)
	}
	return r
}

// Package registry registers the connectors this service ships with.
package registry

import (
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/canvas"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/essentialed"
	"github.com/UnlockedLabs/unlocked-platform-provider/internal/providers/kolibri"
)

// Default is where provider packages register. Aliases are UnlockEd's
// platform types, so a platform record's type finds its connector.
func Default() *providers.Registry {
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

package harness

import (
	"errors"
	"math/rand/v2"
)

// Picker chooses a harness among the installed ones when the caller named none.
type Picker interface {
	Pick(ready []string) (string, error)
}

// RandomPicker picks uniformly at random.
type RandomPicker struct{}

// Pick implements Picker.
func (RandomPicker) Pick(ready []string) (string, error) {
	if len(ready) == 0 {
		return "", errors.New("no harness CLI is installed here")
	}
	return ready[rand.IntN(len(ready))], nil //nolint:gosec // a fair pick, not a secret
}

// InstalledIDs lists the registry's harnesses whose CLI is on this machine.
func (r *Registry) InstalledIDs() []string {
	var ready []string
	for _, id := range r.IDs() {
		if Installed(id) {
			ready = append(ready, id)
		}
	}
	return ready
}

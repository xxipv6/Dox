//go:build !darwin

package secrets

import "testing"

func isolateTestStore(t *testing.T, s *Store) {
	t.Helper()
}

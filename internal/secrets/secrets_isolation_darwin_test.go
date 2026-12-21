//go:build darwin

package secrets

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

var testKeychainSeq atomic.Int64

func isolateTestStore(t *testing.T, s *Store) {
	t.Helper()
	name := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	service := fmt.Sprintf("com.dox.terminal.test.%s.%d.%d", name, os.Getpid(), testKeychainSeq.Add(1))
	s.service = service
	t.Cleanup(func() { _ = keychainDelete(service, keychainAccount) })
}

func TestKeychainHelpers(t *testing.T) {
	service := fmt.Sprintf("com.dox.terminal.test.helpers.%d.%d", os.Getpid(), testKeychainSeq.Add(1))
	t.Cleanup(func() { _ = keychainDelete(service, keychainAccount) })

	if _, err := keychainRead(service, keychainAccount); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("read missing = %v, want errKeychainNotFound", err)
	}
	if err := keychainWrite(service, keychainAccount, "first-value"); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := keychainRead(service, keychainAccount)
	if err != nil || got != "first-value" {
		t.Fatalf("read = %q err=%v", got, err)
	}
	// add-generic-password -U replaces the existing item
	if err := keychainWrite(service, keychainAccount, "second-value"); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = keychainRead(service, keychainAccount)
	if err != nil || got != "second-value" {
		t.Fatalf("read updated = %q err=%v", got, err)
	}
	if err := keychainDelete(service, keychainAccount); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := keychainRead(service, keychainAccount); !errors.Is(err, errKeychainNotFound) {
		t.Fatalf("read after delete = %v, want errKeychainNotFound", err)
	}
}

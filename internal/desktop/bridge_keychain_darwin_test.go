//go:build darwin

package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

var bridgeKeychainSeq atomic.Int64

func isolateTestKeychain(t *testing.T) {
	t.Helper()
	name := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	service := fmt.Sprintf("com.dox.terminal.test.bridge.%s.%d.%d", name, os.Getpid(), bridgeKeychainSeq.Add(1))
	t.Setenv("DOX_KEYCHAIN_SERVICE", service)
	t.Cleanup(func() {
		_ = exec.Command("/usr/bin/security", "delete-generic-password", "-s", service).Run()
	})
}

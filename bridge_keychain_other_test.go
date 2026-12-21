//go:build !darwin

package main

import "testing"

func isolateTestKeychain(t *testing.T) {
	t.Helper()
}

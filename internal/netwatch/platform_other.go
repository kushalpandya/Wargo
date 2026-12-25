// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux && !darwin

package netwatch

// Elsewhere Warden does not look after the network.
func newPlatform() platform { return nil }

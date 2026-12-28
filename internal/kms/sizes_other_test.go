//go:build !linux

package kms

func sizes() map[string][2]uintptr { return nil }

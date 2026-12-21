//go:build !windows

// Package wic is Windows' own JPEG codec; elsewhere there is none.
package wic

import "errors"

const SelfTestArg = "wic-selftest"

type Result struct {
	Encode, Decode bool
	Note           string
}

func Probe() Result { return Result{Note: "Windows' JPEG codec exists only on Windows"} }
func SelfTest() int { return 1 }

func Encode(bgr []byte, w, h, quality int) ([]byte, error) { return nil, errors.New("not Windows") }
func Decode(data, bgr []byte, w, h int) error              { return errors.New("not Windows") }

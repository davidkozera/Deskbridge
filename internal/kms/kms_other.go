//go:build !linux

package kms

import "errors"

type Plane struct {
	ID, CRTC, FB  uint32
	Width, Height int
	Format        uint32
	Pitch         int
	Offset        int
	Modifier      uint64
	HasHandle     bool
}

type Card struct{ Path string }

var ErrNoRights = errors.New("only on Linux")

func Open(string) (*Card, error)         { return nil, ErrNoRights }
func (c *Card) Close()                   {}
func (c *Card) Planes() ([]Plane, error) { return nil, ErrNoRights }
func (c *Card) Grab(uint32, []byte) ([]byte, int, int, uint32, error) {
	return nil, 0, 0, 0, ErrNoRights
}
func (c *Card) Showing(uint32) (uint32, error)   { return 0, ErrNoRights }
func (c *Card) WaitRefresh(uint32) error         { return ErrNoRights }
func (c *Card) Refreshes(uint32) (uint32, error) { return 0, ErrNoRights }

type Read struct {
	Half  bool
	Prev  []byte
	Phase int
	Full  bool
}

func (c *Card) GrabChanged(uint32, []byte, Read) ([]byte, int, int, uint32, []Span, error) {
	return nil, 0, 0, 0, nil, ErrNoRights
}
func Cards() []string             { return nil }
func Find() (*Card, Plane, error) { return nil, Plane{}, ErrNoRights }

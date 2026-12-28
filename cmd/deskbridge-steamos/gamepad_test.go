//go:build linux

package main

import (
	"encoding/binary"
	"testing"
)

func padState(buttons uint16, lt, rt byte, lx, ly, rx, ry int16) []byte {
	b := make([]byte, padStateSize)
	binary.LittleEndian.PutUint16(b, buttons)
	b[2], b[3] = lt, rt
	for i, v := range []int16{lx, ly, rx, ry} {
		binary.LittleEndian.PutUint16(b[4+2*i:], uint16(v))
	}
	return b
}

// events as a map from (type, code) to value.
func asMap(ev []int) map[[2]int]int {
	m := map[[2]int]int{}
	for i := 0; i+2 < len(ev); i += 3 {
		m[[2]int{ev[i], ev[i+1]}] = ev[i+2]
	}
	return m
}

func TestPadEvents(t *testing.T) {
	// The first state says everything: 11 buttons, 2 direction axes, 2
	// triggers, 4 stick axes.
	rest := padState(0, 0, 0, 0, 0, 0, 0)
	if n := len(padEvents(rest, nil)) / 3; n != 19 {
		t.Fatalf("the first state made %d events, want 19", n)
	}
	// A pressed, direction pad up and left, right trigger half, left
	// stick fully up and right.
	now := padState(0x1000|0x0001|0x0004, 0, 128, 32767, 32767, 0, -32768)
	m := asMap(padEvents(now, rest))
	want := map[[2]int]int{
		{evKey, btnA}: 1, {evAbs, absHat0X}: -1, {evAbs, absHat0Y}: -1, {evAbs, absRZ}: 128,
		{evAbs, absX}: 32767, {evAbs, absY}: -32767, // up at the client is positive; on Linux it is negative
		{evAbs, absRY}: 32767, // fully down, turned over and kept in range
	}
	if len(m) != len(want) {
		t.Fatalf("events %v, want %v", m, want)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("event %v is %d, want %d", k, m[k], v)
		}
	}
	// Nothing changed: nothing said.
	if ev := padEvents(now, now); len(ev) != 0 {
		t.Fatalf("an unchanged state made events: %v", ev)
	}
	// Letting go says so; left and right together are neither.
	m = asMap(padEvents(padState(0x0004|0x0008, 0, 0, 0, 0, 0, 0), now))
	if m[[2]int{evKey, btnA}] != 0 || m[[2]int{evAbs, absHat0X}] != 0 || m[[2]int{evAbs, absHat0Y}] != 0 {
		t.Fatalf("letting go: %v", m)
	}
	// Every button reaches a different Linux button.
	seen := map[int]bool{}
	for _, pb := range padButtons {
		if seen[pb.code] {
			t.Fatalf("two buttons share code %#x", pb.code)
		}
		seen[pb.code] = true
	}
}

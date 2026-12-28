//go:build deskbridgetest

package update

import "os"

// Only in programs built with the tag "deskbridgetest", which no released
// program is: where updates are looked for and whose signature is trusted
// can be set from outside, so that a whole program's updating can be
// tried against a stand-in for GitHub and a throwaway key. (A released
// program has none of this in it: it looks to GitHub and trusts
// PublicKey, and nothing in its surroundings can change either.)
func init() {
	if v := os.Getenv("DESKBRIDGE_TEST_UPDATE_API"); v != "" {
		apiBase = v
	}
	if v := os.Getenv("DESKBRIDGE_TEST_UPDATE_DOWNLOADS"); v != "" {
		downloadPrefix = v
	}
	if v := os.Getenv("DESKBRIDGE_TEST_UPDATE_KEY"); v != "" {
		trusted = v
	}
}

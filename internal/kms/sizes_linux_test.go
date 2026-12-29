//go:build linux

package kms

import "unsafe"

// Each layout's size here against the size the kernel's request number
// says it expects (bits 16 to 29 of the number).
func sizes() map[string][2]uintptr {
	want := func(req uintptr) uintptr { return (req >> 16) & 0x3FFF }
	return map[string][2]uintptr{
		"set client cap":  {unsafe.Sizeof(setClientCap{}), want(ioctlSetClientCap)},
		"plane resources": {unsafe.Sizeof(getPlaneRes{}), want(ioctlGetPlaneRes)},
		"plane":           {unsafe.Sizeof(getPlane{}), want(ioctlGetPlane)},
		"picture":         {unsafe.Sizeof(fbCmd2{}), want(ioctlGetFB2)},
		"prime handle":    {unsafe.Sizeof(primeHandle{}), want(ioctlPrimeHandleToFD)},
		"gem close":       {unsafe.Sizeof(gemClose{}), want(ioctlGemClose)},
		"resources":       {unsafe.Sizeof(cardRes{}), want(ioctlGetResources)},
		"wait refresh":    {unsafe.Sizeof(waitVBlank{}), want(ioctlWaitVBlank)},
	}
}

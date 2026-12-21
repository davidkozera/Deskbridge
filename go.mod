module deskbridge

go 1.24

require github.com/godbus/dbus/v5 v5.1.0

require (
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/quic-go/quic-go v0.59.0 // indirect
	golang.org/x/crypto v0.41.0 // indirect
	golang.org/x/net v0.43.0 // indirect
	golang.org/x/sys v0.35.0 // indirect
)

replace golang.org/x/crypto => github.com/golang/crypto v0.41.0

replace golang.org/x/net => github.com/golang/net v0.43.0

replace golang.org/x/sys => github.com/golang/sys v0.35.0

replace golang.org/x/sync => github.com/golang/sync v0.16.0

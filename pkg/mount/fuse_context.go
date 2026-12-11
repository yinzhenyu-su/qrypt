//go:build !(windows && !cgo)

package mount

import "github.com/winfsp/cgofuse/fuse"

// fuseCallerContext reports the credentials of the FUSE caller.
func fuseCallerContext() (uid uint32, gid uint32) {
	uid, gid, _ = fuse.Getcontext()
	return uid, gid
}

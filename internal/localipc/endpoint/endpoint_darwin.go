//go:build darwin

package endpoint

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const unixTempRoot = "/private/tmp"

func renameUnixNoReplace(dirFD int, oldName, newName string) error {
	return unix.RenameatxNp(dirFD, oldName, dirFD, newName, unix.RENAME_EXCL)
}

func unixConfigSpelling(_ string, fd int, opened unix.Stat_t) (string, error) {
	var path [unix.PathMax]byte
	// x/sys exposes F_GETPATH through the integer argument to fcntl.
	// Pin the buffer while its pointer is passed as an integer.
	var pin runtime.Pinner
	pin.Pin(&path)
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&path[0]))))
	pin.Unpin()
	if err != nil {
		return "", fmt.Errorf("F_GETPATH: %w", err)
	}
	canonical := unix.ByteSliceToString(path[:])
	if !filepath.IsAbs(canonical) {
		return "", errors.New("F_GETPATH returned a non-absolute path")
	}
	var named unix.Stat_t
	if err := unix.Lstat(canonical, &named); err != nil {
		return "", err
	}
	if named.Mode&unix.S_IFMT != unix.S_IFDIR || !sameUnixEntry(named, opened) {
		return "", errors.New("F_GETPATH no longer names the opened directory")
	}
	return canonical, nil
}

// Darwin ACLs can grant mutation rights independently of the mode bits.
func checkUnixDirectoryACL(fd int) error {
	attrs := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr:  unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_EXTENDED_SECURITY,
	}
	var data [4096]byte
	// fgetattrlist reads extended security from the verified descriptor.
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&data[0])),
		uintptr(len(data)), unix.FSOPT_REPORT_FULLSIZE, 0)
	if errno != 0 {
		return fmt.Errorf("fgetattrlist: %w", errno)
	}
	const (
		refOffset    = 24 // byte count followed by attribute_set_t
		refSize      = 8  // attrreference_t
		securitySize = 44 // kauth_filesec up to the first entry
		entrySize    = 24 // kauth_ace
	)
	u32 := binary.NativeEndian.Uint32
	size := int(u32(data[:4]))
	if size < refOffset || size > len(data) {
		return fmt.Errorf("%w: invalid Darwin directory attributes", ErrInsecureEndpoint)
	}
	if u32(data[4:8])&unix.ATTR_CMN_EXTENDED_SECURITY == 0 {
		return nil
	}
	if size < refOffset+refSize {
		return fmt.Errorf("%w: truncated Darwin directory ACL reference", ErrInsecureEndpoint)
	}
	start := refOffset + int(int32(u32(data[refOffset:])))
	length := int(u32(data[refOffset+4:]))
	if start < refOffset+refSize || length < securitySize || start+length > size {
		return fmt.Errorf("%w: invalid Darwin directory ACL size", ErrInsecureEndpoint)
	}
	security := data[start : start+length]
	const (
		fileSecurityMagic = 0x012cc16d // KAUTH_FILESEC_MAGIC
		noACL             = 0xffffffff
		aceKind           = 0xf
		acePermit         = 1
		// KAUTH_VNODE rights to add, delete, modify metadata/security or take ownership.
		mutationRights = 1<<2 | 1<<4 | 1<<5 | 1<<6 | 1<<8 | 1<<10 | 1<<12 | 1<<13 | 1<<21 | 1<<23
	)
	count := u32(security[36:40])
	if u32(security[:4]) != fileSecurityMagic ||
		(count != noACL && uint64(count)*entrySize != uint64(length-securitySize)) {
		return fmt.Errorf("%w: invalid Darwin directory ACL", ErrInsecureEndpoint)
	}
	if count == noACL {
		return nil
	}
	for entry := security[securitySize:]; len(entry) != 0; entry = entry[entrySize:] {
		if u32(entry[16:20])&aceKind == acePermit && u32(entry[20:24])&mutationRights != 0 {
			return fmt.Errorf("%w: Darwin directory ACL grants additional mutation rights", ErrInsecureEndpoint)
		}
	}
	return nil
}

var readUnixXucred = unix.GetsockoptXucred

func unixPeerUID(fd int) (uint32, error) {
	cred, err := readUnixXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	if cred.Version != 0 {
		return 0, fmt.Errorf("unsupported LOCAL_PEERCRED version %d", cred.Version)
	}
	return cred.Uid, nil
}

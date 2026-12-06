package agentenv

import (
	"encoding/binary"
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Darwin ACLs can grant access independently of the mode bits.
func checkPrivateACL(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_EXTENDED_SECURITY}
	var data [4096]byte
	_, _, errno := unix.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), unix.FSOPT_REPORT_FULLSIZE, 0)
	if errno != 0 {
		return errno
	}
	const refOffset, refSize, headerSize, entrySize = 24, 8, 44, 24
	u32 := binary.NativeEndian.Uint32
	size := int(u32(data[:4]))
	if size < refOffset || size > len(data) {
		return errors.New("invalid security attributes")
	}
	if u32(data[4:8])&unix.ATTR_CMN_EXTENDED_SECURITY == 0 {
		return nil
	}
	if size < refOffset+refSize {
		return errors.New("invalid ACL reference")
	}
	start := refOffset + int(int32(u32(data[refOffset:])))
	length := int(u32(data[refOffset+4:]))
	if start < refOffset+refSize || length < headerSize || start+length > size {
		return errors.New("invalid ACL size")
	}
	security := data[start : start+length]
	count := u32(security[36:40])
	if u32(security[:4]) != 0x012cc16d || (count != 0xffffffff && uint64(count)*entrySize != uint64(length-headerSize)) {
		return errors.New("invalid ACL")
	}
	if count == 0xffffffff {
		return nil
	}
	for entry := security[headerSize:]; len(entry) != 0; entry = entry[entrySize:] {
		if u32(entry[16:20])&0xf == 1 {
			return errors.New("ACL grants additional access")
		}
	}
	return nil
}

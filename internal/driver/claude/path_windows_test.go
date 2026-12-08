package claude

import (
	"encoding/binary"
	"os"

	"golang.org/x/sys/windows"
)

func fixtureDirectoryLink(target, link string) error {
	// Directory junctions exercise the resolver without symlink privileges.
	name, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return err
	}
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	printable, err := windows.UTF16FromString(target)
	if err != nil {
		return err
	}
	if err := os.Mkdir(link, 0o700); err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		_ = os.Remove(link)
		return err
	}
	data := make([]byte, 16+2*(len(substitute)+len(printable)))
	binary.LittleEndian.PutUint32(data, windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(data[4:], uint16(len(data)-8))
	binary.LittleEndian.PutUint16(data[10:], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(data[12:], uint16(2*len(substitute)))
	binary.LittleEndian.PutUint16(data[14:], uint16(2*(len(printable)-1)))
	for i, code := range append(substitute, printable...) {
		binary.LittleEndian.PutUint16(data[16+2*i:], code)
	}
	var written uint32
	err = windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &written, nil)
	_ = windows.CloseHandle(handle)
	if err != nil {
		_ = os.Remove(link)
	}
	return err
}

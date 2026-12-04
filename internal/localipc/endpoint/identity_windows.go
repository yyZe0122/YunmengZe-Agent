package endpoint

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	pipePrefix        = `\\.\pipe\starscode-core-v1-`
	extendedPrefix    = `\\?\`
	volumeGUIDPrefix  = `\\?\Volume`
	extendedUNCPrefix = `\\?\UNC\`
	deviceUNCPrefix   = `\\.\UNC\`
	volumeNameGUID    = 1 // FILE_NAME_NORMALIZED | VOLUME_NAME_GUID
	volumeNameDOS     = 0 // FILE_NAME_NORMALIZED | VOLUME_NAME_DOS
	lcmapUppercase    = 0x00000200
	fileAllAccess     = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1ff
)

var kernel32 = windows.NewLazySystemDLL("kernel32.dll")
var lcMapStringEx = kernel32.NewProc("LCMapStringEx")

type endpointIdentity struct {
	user, integrity *windows.SID
	elevated        uint32
}

type finalPathQuery func(windows.Handle, *uint16, uint32, uint32) (uint32, error)

func resolve(configDir string) (Endpoint, error) {
	canonical, err := canonicalDirectory(configDir, windows.GetFinalPathNameByHandle)
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint: configuration directory: %w", err)
	}
	identity, err := processIdentity(windows.CurrentProcess())
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint: local process identity: %w", err)
	}
	user, err := sidText(identity.user)
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint: local user SID: %w", err)
	}
	key := endpointKey(user, canonical)
	return Endpoint{address: pipePrefix + key, configDir: canonical, key: key, identity: identity}, nil
}

func canonicalDirectory(path string, query finalPathQuery) (string, error) {
	path, err := normalizeDirectoryPath(path)
	if err != nil {
		return "", err
	}
	h, err := openDirectory(path)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	final, err := finalDirectoryPath(h, query)
	if err != nil {
		return "", err
	}
	root, existing, err := splitFinalDirectory(final)
	if err != nil {
		return "", err
	}
	extendedRoot := extendedDirectoryPath(root)
	names, err := canonicalNames(existing, func(depth int) (bool, error) {
		parent := extendedRoot + strings.Join(existing[:depth], `\`)
		h, err := openDirectory(parent)
		if err != nil {
			return false, err
		}
		defer windows.CloseHandle(h)
		return directoryCaseSensitive(h)
	})
	if err != nil {
		return "", err
	}
	if !hasPathPrefix(root, volumeGUIDPrefix) {
		root, err = invariantUpper(root)
		if err != nil {
			return "", err
		}
	}
	return root + strings.Join(names, `\`), nil
}

func hasPathPrefix(path, prefix string) bool {
	return len(path) >= len(prefix) && strings.EqualFold(path[:len(prefix)], prefix)
}

func normalizeDirectoryPath(path string) (string, error) {
	if strings.HasPrefix(path, extendedPrefix) {
		return path, nil
	}

	src, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", invalidDirectoryPath(path)
	}
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFullPathName(src, uint32(len(buf)), &buf[0], nil)
		if err != nil {
			return "", &os.PathError{Op: "normalize directory", Path: path, Err: err}
		}
		if n < uint32(len(buf)) {
			if !validUTF16(buf[:n]) {
				return "", invalidDirectoryPath(path)
			}
			return extendedDirectoryPath(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n+1)
	}
}

func extendedDirectoryPath(path string) string {
	switch {
	case strings.HasPrefix(path, extendedPrefix):
		return path
	case strings.HasPrefix(path, `\\.\`):
		return extendedPrefix + path[4:]
	case strings.HasPrefix(path, `\\`):
		return extendedUNCPrefix + path[2:]
	default:
		return extendedPrefix + path
	}
}

func validateExtendedDirectoryPath(path string) error {
	body, ok := strings.CutPrefix(path, extendedPrefix)
	if !ok {
		return invalidDirectoryPath(path)
	}
	volume, tail, separated := strings.Cut(body, `\`)
	switch {
	case strings.EqualFold(volume, "UNC"):
		server, rest, _ := strings.Cut(tail, `\`)
		share, remainder, _ := strings.Cut(rest, `\`)
		if server == "." || !validUNCName(server) || !validUNCName(share) ||
			strings.EqualFold(share, "pipe") || strings.EqualFold(share, "mailslot") || strings.EqualFold(share, "IPC$") {
			return invalidDirectoryPath(path)
		}
		tail = remainder
	case separated && len(volume) == 2 && volume[1] == ':' && isASCIILetter(volume[0]):
	case separated && hasPathPrefix(volume, "Volume"):
		guid := volume[len("Volume"):]
		if len(guid) != 38 || guid[0] != '{' || guid[37] != '}' {
			return invalidDirectoryPath(path)
		}
		if _, err := windows.GUIDFromString(guid); err != nil {
			return invalidDirectoryPath(path)
		}
	default:
		return invalidDirectoryPath(path)
	}
	if strings.ContainsRune(tail, ':') {
		return invalidDirectoryPath(path)
	}
	return nil
}

func isASCIILetter(ch byte) bool {
	return 'A' <= ch && ch <= 'Z' || 'a' <= ch && ch <= 'z'
}

func validUNCName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return r < 0x20 || strings.ContainsRune(`<>:"/\|?*`, r)
	})
}

func invalidDirectoryPath(path string) error {
	return &os.PathError{Op: "normalize directory", Path: path, Err: windows.ERROR_INVALID_NAME}
}

func openDirectory(path string) (windows.Handle, error) {
	if err := validateExtendedDirectoryPath(path); err != nil {
		return windows.InvalidHandle, err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, invalidDirectoryPath(path)
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return windows.InvalidHandle, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err == nil && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		err = windows.ERROR_DIRECTORY
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return windows.InvalidHandle, &os.PathError{Op: "inspect directory", Path: path, Err: err}
	}
	return h, nil
}

func finalDirectoryPath(h windows.Handle, query finalPathQuery) (string, error) {
	final, err := finalDirectoryName(h, volumeNameGUID, query)
	if err != windows.ERROR_PATH_NOT_FOUND {
		return final, err
	}
	// SMB shares have no volume GUID. Accept only a final UNC name here.
	final, err = finalDirectoryName(h, volumeNameDOS, query)
	if err == nil && !hasPathPrefix(final, extendedUNCPrefix) {
		return "", errors.New("final path has neither a volume GUID nor a UNC root")
	}
	return final, err
}

func finalDirectoryName(h windows.Handle, flags uint32, query finalPathQuery) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := query(h, &buf[0], uint32(len(buf)), flags)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			if !validUTF16(buf[:n]) {
				return "", errors.New("invalid UTF-16 directory name")
			}
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}

func validUTF16(value []uint16) bool {
	for i := 0; i < len(value); i++ {
		unit := value[i]
		if unit < 0xd800 || unit > 0xdfff {
			continue
		}
		if unit > 0xdbff || i+1 == len(value) || value[i+1] < 0xdc00 || value[i+1] > 0xdfff {
			return false
		}
		i++
	}
	return true
}

func splitFinalDirectory(path string) (string, []string, error) {
	var root, tail string
	if hasPathPrefix(path, volumeGUIDPrefix) {
		var volume string
		volume, tail, _ = strings.Cut(path[len(volumeGUIDPrefix):], `\`)
		guid, err := windows.GUIDFromString(volume)
		if err != nil {
			return "", nil, err
		}
		root = volumeGUIDPrefix + strings.ToLower(guid.String()) + `\`
	} else {
		switch {
		case hasPathPrefix(path, extendedUNCPrefix):
			path = path[len(extendedUNCPrefix):]
		case hasPathPrefix(path, deviceUNCPrefix):
			path = path[len(deviceUNCPrefix):]
		case strings.HasPrefix(path, `\\`):
			path = path[2:]
		default:
			return "", nil, errors.New("invalid final volume path")
		}
		server, rest, _ := strings.Cut(path, `\`)
		share, remainder, _ := strings.Cut(rest, `\`)
		if server == "" || server == "." || server == "?" || share == "" {
			return "", nil, errors.New("invalid final UNC path")
		}
		root, tail = `\\`+server+`\`+share+`\`, remainder
	}
	tail = strings.TrimRight(tail, `\`)
	if tail == "" {
		return root, nil, nil
	}
	return root, strings.Split(tail, `\`), nil
}

func canonicalNames(existing []string, caseSensitive func(depth int) (bool, error)) ([]string, error) {
	names := make([]string, len(existing))
	for depth, name := range existing {
		sensitive, err := caseSensitive(depth)
		if err != nil {
			return nil, err
		}
		if !sensitive {
			name, err = invariantUpper(name)
			if err != nil {
				return nil, err
			}
		}
		names[depth] = name
	}
	return names, nil
}

func directoryCaseSensitive(h windows.Handle) (bool, error) {
	var flags uint32
	err := windows.GetFileInformationByHandleEx(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	if err == nil {
		return flags&windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR != 0, nil
	}
	switch err {
	case windows.ERROR_INVALID_PARAMETER, windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_FUNCTION:
		var volumeFlags uint32
		if volumeErr := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &volumeFlags, nil, 0); volumeErr != nil {
			return false, errors.Join(err, volumeErr)
		}
		if volumeFlags&windows.FILE_CASE_SENSITIVE_SEARCH == 0 {
			return false, nil
		}
	}
	return false, fmt.Errorf("query directory case sensitivity: %w", err)
}

func invariantUpper(value string) (string, error) {
	src, err := windows.UTF16FromString(value)
	if err != nil {
		return "", err
	}
	var invariant uint16 // LOCALE_NAME_INVARIANT is L"".
	n, _, callErr := lcMapStringEx.Call(uintptr(unsafe.Pointer(&invariant)), lcmapUppercase,
		uintptr(unsafe.Pointer(&src[0])), uintptr(len(src)), 0, 0, 0, 0, 0)
	if n == 0 {
		return "", callErr
	}
	dst := make([]uint16, n)
	n, _, callErr = lcMapStringEx.Call(uintptr(unsafe.Pointer(&invariant)), lcmapUppercase,
		uintptr(unsafe.Pointer(&src[0])), uintptr(len(src)), uintptr(unsafe.Pointer(&dst[0])), uintptr(len(dst)), 0, 0, 0)
	if n == 0 {
		return "", callErr
	}
	return windows.UTF16ToString(dst[:n]), nil
}

func sidText(sid *windows.SID) (string, error) {
	var name *uint16
	if err := windows.ConvertSidToStringSid(sid, &name); err != nil {
		return "", err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(name)))
	return windows.UTF16PtrToString(name), nil
}

func processIdentity(process windows.Handle) (endpointIdentity, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return endpointIdentity{}, fmt.Errorf("open process token: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return endpointIdentity{}, fmt.Errorf("TokenUser: %w", err)
	}
	var size uint32
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, nil, 0, &size); err != windows.ERROR_INSUFFICIENT_BUFFER {
		return endpointIdentity{}, fmt.Errorf("measure TokenIntegrityLevel: %w", err)
	}
	label := make([]byte, size)
	// GetTokenInformation writes an absolute pointer into this buffer. Keep
	// its backing array off the moving goroutine stack.
	var pins runtime.Pinner
	pins.Pin(&label[0])
	defer pins.Unpin()
	if err := windows.GetTokenInformation(token, windows.TokenIntegrityLevel, &label[0], size, &size); err != nil {
		return endpointIdentity{}, fmt.Errorf("TokenIntegrityLevel: %w", err)
	}
	var elevated uint32
	if err := windows.GetTokenInformation(token, windows.TokenElevation, (*byte)(unsafe.Pointer(&elevated)), uint32(unsafe.Sizeof(elevated)), &size); err != nil {
		return endpointIdentity{}, fmt.Errorf("TokenElevation: %w", err)
	}
	return endpointIdentity{user: user.User.Sid, integrity: (*windows.SIDAndAttributes)(unsafe.Pointer(&label[0])).Sid, elevated: elevated}, nil
}

func (id endpointIdentity) pipeSecurity() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := sidText(id.user)
	if err != nil {
		return nil, fmt.Errorf("pipe owner SID: %w", err)
	}
	level, err := sidText(id.integrity)
	if err != nil {
		return nil, fmt.Errorf("pipe integrity SID: %w", err)
	}
	return windows.SecurityDescriptorFromString("O:" + user + "D:P(A;;FA;;;" + user + ")S:(ML;;NW;;;" + level + ")")
}

func (id endpointIdentity) verifyPipeSecurity(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("%w: query pipe security: %w", ErrIdentityMismatch, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("%w: query pipe owner: %w", ErrIdentityMismatch, err)
	}
	if owner == nil || !id.user.Equals(owner) {
		return fmt.Errorf("%w: pipe owner SID", ErrIdentityMismatch)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("%w: query pipe DACL: %w", ErrIdentityMismatch, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("%w: query pipe security control: %w", ErrIdentityMismatch, err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 || dacl == nil || dacl.AceCount != 1 {
		return fmt.Errorf("%w: unexpected pipe DACL", ErrIdentityMismatch)
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		return fmt.Errorf("%w: read pipe ACE: %w", ErrIdentityMismatch, err)
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 || ace.Mask != fileAllAccess ||
		!id.user.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		return fmt.Errorf("%w: unexpected pipe ACE", ErrIdentityMismatch)
	}
	return nil
}

func (id endpointIdentity) verifyProcess(h windows.Handle, getPID func(windows.Handle, *uint32) error, readIdentity func(windows.Handle) (endpointIdentity, error)) error {
	var pid uint32
	if err := getPID(h, &pid); err != nil {
		return fmt.Errorf("%w: query pipe peer process ID: %w", ErrIdentityMismatch, err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("%w: open pipe peer process: %w", ErrIdentityMismatch, err)
	}
	defer windows.CloseHandle(process)
	peer, err := readIdentity(process)
	if err != nil {
		return fmt.Errorf("%w: query pipe peer token: %w", ErrIdentityMismatch, err)
	}
	if !id.user.Equals(peer.user) || !id.integrity.Equals(peer.integrity) || id.elevated != peer.elevated {
		return fmt.Errorf("%w: pipe peer user, integrity or elevation", ErrIdentityMismatch)
	}
	return nil
}

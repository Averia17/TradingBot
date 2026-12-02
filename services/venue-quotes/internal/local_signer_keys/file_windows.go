package local_signer_keys

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func CreatePrivateJournal(path string, header []byte) error {
	path, name, err := keyFilePath(path)
	if err != nil {
		return err
	}
	return writeNewKeyFile(path, name, header)
}

func WithPrivateJournal(ctx context.Context, path string, maxSize int64, run func(*os.File) error) error {
	_, name, err := keyFilePath(path)
	if err != nil {
		return err
	}
	// An exclusive handle serializes readers and commits across signer
	// processes. Windows releases the handle if a process crashes.
	var handle windows.Handle
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		handle, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
			windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	file := os.NewFile(uintptr(handle), "local signer journal")
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 ||
		info.NumberOfLinks != 1 || info.FileSizeHigh != 0 || int64(info.FileSizeLow) > maxSize || !hasPrivatePermissions(handle) {
		return ErrInvalid
	}
	return run(file)
}

func keyFilePath(path string) (string, *uint16, error) {
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || len(volume) != 2 || volume[1] != ':' || strings.ContainsRune(path[2:], ':') {
		return "", nil, ErrInvalid
	}
	path = filepath.Clean(path)
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", nil, ErrInvalid
	}
	return path, name, nil
}

func writeNewKeyFile(path string, name *uint16, data []byte) error {
	current, err := currentSID()
	if err != nil {
		return err
	}
	sid := current.String()
	security, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;FA;;;" + sid + ")")
	if err != nil {
		return ErrUnavailable
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: security}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	tempPath := filepath.Join(filepath.Dir(path), ".tradingbot-key-"+rand.Text())
	_, tempName, err := keyFilePath(tempPath)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(tempName, windows.GENERIC_WRITE, 0, &attributes,
		windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer os.Remove(tempPath)
	file := os.NewFile(uintptr(handle), tempPath)
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	if closeErr := file.Close(); writeErr != nil || syncErr != nil || closeErr != nil {
		return ErrUnavailable
	}
	if err := windows.MoveFileEx(tempName, name, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return os.ErrExist
		}
		return ErrUnavailable
	}
	return nil
}

func readKeyFile(name *uint16) ([]byte, error) {
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, ErrUnavailable
	}
	file := os.NewFile(uintptr(handle), "local signer key")
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 ||
		info.NumberOfLinks != 1 || info.FileSizeHigh != 0 || info.FileSizeLow > maxKeyFileSize || !hasPrivatePermissions(handle) {
		return nil, ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxKeyFileSize+1))
	if err != nil || len(data) > maxKeyFileSize {
		return nil, ErrUnavailable
	}
	return data, nil
}

func hasPrivatePermissions(handle windows.Handle) bool {
	sid, err := currentSID()
	if err != nil {
		return false
	}
	security, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, ownerErr := security.Owner()
	control, _, controlErr := security.Control()
	dacl, _, daclErr := security.DACL()
	if ownerErr != nil || owner == nil || !owner.Equals(sid) || controlErr != nil || control&windows.SE_DACL_PROTECTED == 0 ||
		daclErr != nil || dacl == nil || dacl.AceCount != 1 {
		return false
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil || ace == nil ||
		ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 {
		return false
	}
	return (*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(sid)
}

package realize

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	fileObject    = 1
	ownerSecurity = 1
	groupSecurity = 2
	daclSecurity  = 4
)

var (
	advapi32         = syscall.NewLazyDLL("advapi32.dll")
	getSecurityInfo  = advapi32.NewProc("GetSecurityInfo")
	toSecurityString = advapi32.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
)

func windowsSecurity(file *os.File) (string, string, error) {
	var owner *syscall.SID
	var descriptor *byte
	code, _, _ := getSecurityInfo.Call(file.Fd(), fileObject, ownerSecurity|groupSecurity|daclSecurity,
		uintptr(unsafe.Pointer(&owner)), 0, 0, 0, uintptr(unsafe.Pointer(&descriptor)))
	if code != 0 {
		return "", "", fmt.Errorf("inspect Windows file owner and ACL: %w", syscall.Errno(code))
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(descriptor)))
	if owner == nil {
		return "", "", errors.New("Windows file has no recorded owner")
	}
	sddl, err := windowsSecurityString(descriptor, ownerSecurity|groupSecurity|daclSecurity)
	sid, sidErr := owner.String()
	return sid, sddl, errors.Join(err, sidErr)
}

func windowsSecurityString(descriptor *byte, flags uintptr) (string, error) {
	var sddl *uint16
	var length uint32
	ok, _, err := toSecurityString.Call(uintptr(unsafe.Pointer(descriptor)), 1, flags,
		uintptr(unsafe.Pointer(&sddl)), uintptr(unsafe.Pointer(&length)))
	if ok == 0 {
		return "", fmt.Errorf("read Windows security descriptor: %w", err)
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(sddl)))
	return syscall.UTF16ToString(unsafe.Slice(sddl, length)), nil
}

func privateWindowsDescriptor(owner string) (*windows.SECURITY_DESCRIPTOR, error) {
	if owner == "" {
		return nil, errors.New("Windows file has no usable owner SID")
	}
	return windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + owner + ")(A;;FA;;;SY)")
}

func isWindowsPrivate(owner, security string) (bool, error) {
	expected, err := privateWindowsDescriptor(owner)
	if err != nil {
		return false, err
	}
	dacl, err := windowsSecurityString((*byte)(unsafe.Pointer(expected)), daclSecurity)
	if err != nil {
		return false, err
	}
	// A null, inherited, or extended DACL must never count as private.
	_, actual, hasDACL := strings.Cut(security, "D:")
	flags, aces, hasACE := strings.Cut(actual, "(")
	// ACL auto-inheritance history does not grant access when the protected ACEs are exact.
	flags = strings.ReplaceAll(strings.ReplaceAll(flags, "AI", ""), "AR", "")
	return hasDACL && hasACE && "D:"+flags+"("+aces == dacl, nil
}

func verifyPrivateJournalFile(info os.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return errors.New("Windows transaction record does not have the expected private ACL")
	}
	return nil
}

func createTransactionTemporary(root *os.Root, name string, mode os.FileMode) (file *os.File, err error) {
	if mode != 0o600 {
		return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
	parent, err := openRegular(root, path.Dir(name), os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := parent.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
			if file != nil {
				err = errors.Join(err, file.Close(), root.Remove(name))
				file = nil
			}
		}
	}()
	info, err := transactionFileInfo(parent)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("temporary file parent %q is not a directory", path.Dir(name))
	}
	// TOKEN_OWNER returns a pointer to the default owner SID within the buffer.
	var tokenOwner struct {
		SID *windows.SID
		_   [8 + 15*4]byte // Maximum SID size, including its 15 subauthorities.
	}
	var size uint32
	if err := windows.GetTokenInformation(windows.GetCurrentThreadEffectiveToken(), windows.TokenOwner,
		(*byte)(unsafe.Pointer(&tokenOwner)), uint32(unsafe.Sizeof(tokenOwner)), &size); err != nil {
		return nil, fmt.Errorf("query Windows default file owner: %w", err)
	}
	if tokenOwner.SID == nil {
		return nil, errors.New("Windows access token has no default owner SID")
	}
	descriptor, err := privateWindowsDescriptor(tokenOwner.SID.String())
	if err != nil {
		return nil, fmt.Errorf("construct private transaction ACL: %w", err)
	}
	base, err := windows.NewNTUnicodeString(path.Base(name))
	if err != nil {
		return nil, err
	}
	// Create relative to the held directory. The DACL applies to the new
	// object before it has a name that another handle can open.
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()), ObjectName: base,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE, SecurityDescriptor: descriptor,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	const access = windows.FILE_GENERIC_WRITE | windows.FILE_READ_ATTRIBUTES | windows.FILE_READ_EA
	if err := windows.NtCreateFile(&handle, access, &attrs, &windows.IO_STATUS_BLOCK{}, nil,
		windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		return nil, fmt.Errorf("create private Windows transaction file: %w", err)
	}
	return os.NewFile(uintptr(handle), name), nil
}

func prepareTransactionReplacement(root *os.Root, filename string, stage *os.File, mode os.FileMode) (err error) {
	if !supportedWindowsMode(mode) {
		return fmt.Errorf("Windows transaction cannot faithfully set file mode %03o", mode)
	}
	if mode == 0o600 {
		info, err := transactionFileInfo(stage)
		if err != nil {
			return err
		}
		if err := verifyPrivateJournalFile(info); err != nil {
			return err
		}
	}
	live, err := openRegular(root, filename, os.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, live.Close()) }()
	// Root.Rename may use POSIX replacement semantics. Require the
	// existing object's delete sharing first so an editor that withheld
	// it gets a native sharing error rather than a detached file.
	const deleteAccess = 0x10000
	deletable, err := reopenTransactionHandle(live, deleteAccess)
	if err != nil {
		return fmt.Errorf("verify Windows destination allows replacement: %w", err)
	}
	if err := syscall.CloseHandle(deletable); err != nil {
		return err
	}
	liveInfo, err := transactionFileInfo(live)
	if err != nil {
		return err
	}
	stageInfo, err := transactionFileInfo(stage)
	if err != nil {
		return err
	}
	if liveInfo.Mode().Perm() != mode || stageInfo.Mode().Perm() != mode {
		return errors.New("Windows transaction replacement would change the existing file mode")
	}
	if err := verifyWindowsReplacementMetadata(live, stage); err != nil {
		return err
	}
	if transactionSecurity(liveInfo) != transactionSecurity(stageInfo) {
		return errors.New("Windows transaction replacement would change the existing owner, group or DACL")
	}
	return nil
}

func readPrivateJournalFile(root *os.Root, name string) (_ []byte, err error) {
	file, err := openRegular(root, name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := transactionFileInfo(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Windows transaction record is not a regular file")
	}
	if err := verifyPrivateJournalFile(info); err != nil {
		return nil, err
	}
	return io.ReadAll(file)
}

func supportedWindowsMode(mode os.FileMode) bool { return mode == 0o600 || mode == 0o666 }

// These metadata shapes cannot be reconstructed from the current journal.
func verifyWindowsReplacementMetadata(file, stage *os.File) error {
	var current, next syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &current); err != nil {
		return err
	}
	if err := syscall.GetFileInformationByHandle(syscall.Handle(stage.Fd()), &next); err != nil {
		return err
	}
	const writeAttributes = syscall.FILE_ATTRIBUTE_ARCHIVE | syscall.FILE_ATTRIBUTE_NORMAL
	if current.NumberOfLinks != 1 || current.FileAttributes&^writeAttributes != next.FileAttributes&^writeAttributes {
		return errors.New("Windows transaction cannot preserve the existing links or file attributes")
	}
	return verifyWindowsDefaultDataStream(file)
}

func verifyWindowsDefaultDataStream(file *os.File) error {
	var stream struct {
		Next, NameBytes  uint32
		Size, Allocation int64
		Name             [16]uint16
	}
	const fileStreamInfo = 7
	ok, _, err := getFileInfo.Call(file.Fd(), fileStreamInfo, uintptr(unsafe.Pointer(&stream)), unsafe.Sizeof(stream))
	if ok == 0 {
		if errors.Is(err, syscall.ERROR_HANDLE_EOF) {
			return nil // An empty file may have no allocated stream.
		}
		return fmt.Errorf("cannot verify that the Windows file has only its default data stream: %w", err)
	}
	if stream.Next != 0 || stream.NameBytes != 14 || syscall.UTF16ToString(stream.Name[:7]) != "::$DATA" {
		return errors.New("Windows transaction cannot preserve additional data streams")
	}
	return nil
}

func verifyRealizationRemovalStreams(root *os.Root, name string, current journalFileSnapshot) (err error) {
	file, err := openMatchedFileForSync(root, name, current.mode, current.generation, current.security)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return verifyWindowsDefaultDataStream(file)
}

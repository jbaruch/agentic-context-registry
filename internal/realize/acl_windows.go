package realize

import (
	"errors"
	"fmt"
	"io"

	"io/fs"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

const (
	fileObject    = 1
	ownerSecurity = 1
	groupSecurity = 2
	daclSecurity  = 4
	protectedDACL = 0x80000000
)

var (
	advapi32             = syscall.NewLazyDLL("advapi32.dll")
	getSecurityInfo      = advapi32.NewProc("GetSecurityInfo")
	setSecurityInfo      = advapi32.NewProc("SetSecurityInfo")
	getDACL              = advapi32.NewProc("GetSecurityDescriptorDacl")
	toSecurityDescriptor = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	toSecurityString     = advapi32.NewProc("ConvertSecurityDescriptorToStringSecurityDescriptorW")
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

func withPrivateDACL(owner string, fn func(*byte) error) error {
	if owner == "" {
		return errors.New("Windows file has no usable owner SID")
	}
	sddl, err := syscall.UTF16PtrFromString("D:P(A;;FA;;;" + owner + ")(A;;FA;;;SY)")
	if err != nil {
		return err
	}
	var descriptor *byte
	ok, _, err := toSecurityDescriptor.Call(uintptr(unsafe.Pointer(sddl)), 1, uintptr(unsafe.Pointer(&descriptor)), 0)
	if ok == 0 {
		return fmt.Errorf("construct private transaction ACL: %w", err)
	}
	defer syscall.LocalFree(syscall.Handle(unsafe.Pointer(descriptor)))
	return fn(descriptor)
}

func isWindowsPrivate(file *os.File) (bool, error) {
	owner, security, err := windowsSecurity(file)
	if err != nil {
		return false, err
	}
	var private bool
	err = withPrivateDACL(owner, func(expected *byte) error {
		dacl, err := windowsSecurityString(expected, daclSecurity)
		if err == nil {
			// The complete descriptor ends with its DACL. A null,
			// inherited, or extended ACL must never count as private.
			_, actual, hasDACL := strings.Cut(security, "D:")
			flags, aces, hasACE := strings.Cut(actual, "(")
			// ACL auto-inheritance history can survive protection. It
			// does not grant access when the protected ACEs are exact.
			flags = strings.ReplaceAll(strings.ReplaceAll(flags, "AI", ""), "AR", "")
			private = hasDACL && hasACE && "D:"+flags+"("+aces == dacl
		}
		return err
	})
	return private, err
}

func verifyPrivateJournalFile(info os.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return errors.New("Windows transaction record does not have the expected private ACL")
	}
	return nil
}

func setWindowsPrivate(file *os.File) error {
	owner, _, err := windowsSecurity(file)
	if err != nil {
		return err
	}
	const writeDAC = 0x40000
	handle, err := reopenTransactionHandle(file, writeDAC)
	if err != nil {
		return fmt.Errorf("open Windows journal image for ACL protection: %w", err)
	}
	err = withPrivateDACL(owner, func(descriptor *byte) error {
		var present, defaulted int32
		var dacl *byte
		ok, _, err := getDACL.Call(uintptr(unsafe.Pointer(descriptor)), uintptr(unsafe.Pointer(&present)),
			uintptr(unsafe.Pointer(&dacl)), uintptr(unsafe.Pointer(&defaulted)))
		if ok == 0 {
			return fmt.Errorf("get private transaction ACL: %w", err)
		}
		if present == 0 || dacl == nil {
			return errors.New("constructed private transaction ACL is missing")
		}
		code, _, _ := setSecurityInfo.Call(uintptr(handle), fileObject, daclSecurity|protectedDACL,
			0, 0, uintptr(unsafe.Pointer(dacl)), 0)
		if code != 0 {
			return fmt.Errorf("set private transaction ACL: %w", syscall.Errno(code))
		}
		return nil
	})
	if err := errors.Join(err, syscall.CloseHandle(handle)); err != nil {
		return err
	}
	private, err := isWindowsPrivate(file)
	if err != nil {
		return err
	}
	if !private {
		return errors.New("Windows did not retain the private transaction ACL")
	}
	return nil
}

func prepareTransactionReplacement(root *os.Root, filename string, stage *os.File, mode os.FileMode) (err error) {
	if !supportedWindowsMode(mode) {
		return fmt.Errorf("Windows transaction cannot faithfully set file mode %03o", mode)
	}
	if mode == 0o600 {
		if err := setWindowsPrivate(stage); err != nil {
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
	_, liveACL, err := windowsSecurity(live)
	if err != nil {
		return err
	}
	_, stageACL, err := windowsSecurity(stage)
	if err != nil {
		return err
	}
	if liveACL != stageACL {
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

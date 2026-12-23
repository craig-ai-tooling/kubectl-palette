//go:build windows

package session

import (
	"os"
	"syscall"
	"unsafe"
)

// LockFileEx comes from kernel32 directly: golang.org/x/sys/windows has it, but that would
// be a new direct dependency for two calls.
var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

const (
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2
	errLockViolation        = syscall.Errno(33) // ERROR_LOCK_VIOLATION
)

// Lock is an exclusive file lock. Windows releases it when the process ends.
type Lock struct{ f *os.File }

// LockFile blocks until it holds an exclusive lock on path, creating it if needed.
func LockFile(path string) (*Lock, error) { return lockFile(path, false) }

// TryLockFile returns (nil, nil) when another process holds the lock.
func TryLockFile(path string) (*Lock, error) { return lockFile(path, true) }

func lockFile(path string, try bool) (*Lock, error) {
	if err := os.MkdirAll(dirOf(path), 0o700); err != nil {
		return nil, err
	}
	f, err := openShared(path)
	if err != nil {
		return nil, err
	}
	how := uintptr(lockfileExclusiveLock)
	if try {
		how |= lockfileFailImmediately
	}
	var ol syscall.Overlapped
	r, _, errno := procLockFileEx.Call(f.Fd(), how, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r == 0 {
		f.Close()
		if try && errno == errLockViolation {
			return nil, nil
		}
		return nil, &os.PathError{Op: "lock", Path: path, Err: errno}
	}
	return &Lock{f: f}, nil
}

// openShared opens or creates path so that it can still be deleted while it is open, as on
// Unix. os.OpenFile does not allow that, and a logout would then fail on the lock file of a
// login that is waiting for its browser.
func openShared(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if h == syscall.InvalidHandle {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// Unlock releases the lock.
func (l *Lock) Unlock() {
	if l == nil || l.f == nil {
		return
	}
	var ol syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(l.f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	l.f.Close()
}

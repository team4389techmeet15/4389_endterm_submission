//go:build darwin

package main

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <sys/param.h>
#include <sys/un.h>

// This C code calls only Security.framework and the CoreFoundation types
// that its API takes and returns.

enum { al_max_cdhash = 32, al_max_path = MAXPATHLEN };

// al_copy_cdhash copies the cdhash (kSecCodeInfoUnique) of code into out.
static OSStatus al_copy_cdhash(SecStaticCodeRef code, UInt8 *out, CFIndex *out_len) {
	CFDictionaryRef info = NULL;
	OSStatus st = SecCodeCopySigningInformation(code, kSecCSDefaultFlags, &info);
	if (st != errSecSuccess) {
		return st;
	}
	CFTypeRef unique = CFDictionaryGetValue(info, kSecCodeInfoUnique);
	if (unique == NULL || CFGetTypeID(unique) != CFDataGetTypeID() ||
	    CFDataGetLength(unique) < 1 || CFDataGetLength(unique) > al_max_cdhash) {
		CFRelease(info);
		return errSecCSUnsigned;
	}
	*out_len = CFDataGetLength(unique);
	CFDataGetBytes(unique, CFRangeMake(0, *out_len), out);
	CFRelease(info);
	return errSecSuccess;
}

// al_copy_path copies the file system path of code (its bundle, or its
// Mach-O file when it has no bundle) into out, NUL-terminated.
static OSStatus al_copy_path(SecStaticCodeRef code, UInt8 *out, CFIndex out_cap) {
	CFURLRef url = NULL;
	OSStatus st = SecCodeCopyPath(code, kSecCSDefaultFlags, &url);
	if (st != errSecSuccess) {
		return st;
	}
	Boolean ok = CFURLGetFileSystemRepresentation(url, true, out, out_cap);
	CFRelease(url);
	return ok ? errSecSuccess : errSecCSInternalError;
}

// al_peer_identity finds the running code that tok names, checks its
// signature and returns its cdhash and its path.
static OSStatus al_peer_identity(const audit_token_t *tok, UInt8 *out, CFIndex *out_len, UInt8 *path, CFIndex path_cap) {
	CFDataRef token = CFDataCreate(NULL, (const UInt8 *)tok, sizeof *tok);
	if (token == NULL) {
		return errSecAllocate;
	}
	const void *keys[] = {kSecGuestAttributeAudit};
	const void *values[] = {token};
	CFDictionaryRef attrs = CFDictionaryCreate(NULL, keys, values, 1,
		&kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFRelease(token);
	if (attrs == NULL) {
		return errSecAllocate;
	}
	SecCodeRef code = NULL;
	OSStatus st = SecCodeCopyGuestWithAttributes(NULL, attrs, kSecCSDefaultFlags, &code);
	CFRelease(attrs);
	if (st != errSecSuccess) {
		return st;
	}
	st = SecCodeCheckValidity(code, kSecCSDefaultFlags, NULL);
	if (st == errSecSuccess) {
		st = al_copy_cdhash(code, out, out_len);
	}
	if (st == errSecSuccess) {
		st = al_copy_path(code, path, path_cap);
	}
	CFRelease(code);
	return st;
}

// al_static_cdhash returns the cdhash of the code on disk at path, a bundle
// (its main executable) or a Mach-O file.
static OSStatus al_static_cdhash(const UInt8 *path, CFIndex path_len, UInt8 *out, CFIndex *out_len) {
	CFURLRef url = CFURLCreateFromFileSystemRepresentation(NULL, path, path_len, false);
	if (url == NULL) {
		return errSecAllocate;
	}
	SecStaticCodeRef code = NULL;
	OSStatus st = SecStaticCodeCreateWithPath(url, kSecCSDefaultFlags, &code);
	CFRelease(url);
	if (st != errSecSuccess) {
		return st;
	}
	st = al_copy_cdhash(code, out, out_len);
	CFRelease(code);
	return st;
}
*/
import "C"

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// sealCheckTimeout bounds the check of the app's seal at start. It hashes
// every file of the app, the detector model included.
const sealCheckTimeout = 5 * time.Minute

// The audit token is read in Go, where internal/archtest sees the socket
// call. The standard library has no audit token getter. ICMPv6Filter is its
// one getsockopt result of eight uint32 values, which is the layout of
// audit_token_t, and these two lines fail to compile if the sizes differ.
var (
	_ [unsafe.Sizeof(syscall.ICMPv6Filter{}) - C.sizeof_audit_token_t]struct{}
	_ [C.sizeof_audit_token_t - unsafe.Sizeof(syscall.ICMPv6Filter{})]struct{}
)

// peerToken is a peer audit token: eight words that name one process image,
// including its PID and its pidversion, which changes at each exec.
type peerToken [8]uint32

// peerCDHash returns the peer audit token of c, and the cdhash and real path
// of the process it names, after macOS confirms that the code signature of
// that process is valid.
//
// The token is not fixed at connect time. The kernel looks it up on each
// query, from the process that used the socket last: after an exec it names
// the new image, and after another process that shares the descriptor sends
// or reads, it names that process. One check therefore says nothing about
// later requests. The lease checks the peer again before each request and
// requires the same token each time, and each request must carry the nonce
// that the host sends after its first check, so a request written before an
// exec is refused.
func peerCDHash(c *net.UnixConn) (peerToken, []byte, string, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return peerToken{}, nil, "", err
	}
	var tok *syscall.ICMPv6Filter
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		tok, sockErr = syscall.GetsockoptICMPv6Filter(int(fd), C.SOL_LOCAL, C.LOCAL_PEERTOKEN)
	}); err != nil {
		return peerToken{}, nil, "", err
	}
	if sockErr != nil {
		return peerToken{}, nil, "", fmt.Errorf("read the peer's audit token: %w", sockErr)
	}
	// A short read is not checked: the kernel copies all 32 bytes, and a token
	// left zeroed fails the SecCode lookup in tokenIdentity, so the check
	// fails closed.
	hash, path, err := tokenIdentity(peerToken(tok.Filt))
	if err != nil {
		return peerToken{}, nil, "", err
	}
	return peerToken(tok.Filt), hash, path, nil
}

// tokenIdentity returns the cdhash and the real path of the running code that
// tok names, after macOS confirms that its code signature is valid. The path
// is the code's bundle, or its Mach-O file when it has no bundle.
func tokenIdentity(tok peerToken) ([]byte, string, error) {
	var ctok C.audit_token_t
	for i, v := range tok {
		ctok.val[i] = C.uint(v)
	}
	var out [C.al_max_cdhash]byte
	var n C.CFIndex
	var path [C.al_max_path]byte
	st := C.al_peer_identity(&ctok, (*C.UInt8)(unsafe.Pointer(&out[0])), &n,
		(*C.UInt8)(unsafe.Pointer(&path[0])), C.CFIndex(len(path)))
	if st != C.errSecSuccess {
		return nil, "", fmt.Errorf("check the peer's code signature: OSStatus %d", int32(st))
	}
	end := bytes.IndexByte(path[:], 0)
	if end < 1 {
		return nil, "", errors.New("the peer's path is empty")
	}
	real, err := filepath.EvalSymlinks(string(path[:end]))
	if err != nil {
		return nil, "", fmt.Errorf("resolve the peer's path: %w", err)
	}
	return bytes.Clone(out[:n]), real, nil
}

// bundleCDHash returns the cdhash of the main executable of the bundle at
// the absolute path bundle, read from disk.
func bundleCDHash(bundle string) ([]byte, error) {
	if !filepath.IsAbs(bundle) {
		return nil, errors.New("the bundle path must be absolute")
	}
	path := []byte(bundle)
	var out [C.al_max_cdhash]byte
	var n C.CFIndex
	st := C.al_static_cdhash((*C.UInt8)(unsafe.Pointer(&path[0])), C.CFIndex(len(path)),
		(*C.UInt8)(unsafe.Pointer(&out[0])), &n)
	if st != C.errSecSuccess {
		return nil, fmt.Errorf("read the cdhash of %s: OSStatus %d", bundle, int32(st))
	}
	return bytes.Clone(out[:n]), nil
}

// verifyPeer accepts a connection only while the process that its peer audit
// token names has a valid code signature, the cdhash want, and runs from the
// bundle at wantPath, a real absolute path. The cdhash alone names the code
// and not the bundle around it: a copy of the app runs the same main program
// with other files around it. It returns the token it checked.
func verifyPeer(want []byte, wantPath string) func(*net.UnixConn) (peerToken, error) {
	want = bytes.Clone(want)
	return func(c *net.UnixConn) (peerToken, error) {
		if len(want) == 0 {
			return peerToken{}, errors.New("no expected cdhash")
		}
		if !filepath.IsAbs(wantPath) {
			return peerToken{}, errors.New("no expected path")
		}
		tok, got, path, err := peerCDHash(c)
		if err != nil {
			return peerToken{}, err
		}
		if !bytes.Equal(got, want) {
			return peerToken{}, fmt.Errorf("the peer's cdhash %x is not the app's", got)
		}
		if path != filepath.Clean(wantPath) {
			return peerToken{}, errors.New("the peer does not run from the app that holds this host")
		}
		return tok, nil
	}
}

// checkAppSeal reports whether the app bundle at the absolute path bundle,
// with all its nested code and sealed files, passes
// codesign --verify --deep --strict. The host runs codesign itself, because
// SecStaticCodeCheckValidity passes a sealed link that points out of the
// bundle with every public flag, and --strict refuses it.
func checkAppSeal(bundle string) error {
	if !filepath.IsAbs(bundle) {
		return errors.New("the app path must be absolute")
	}
	ctx, cancel := context.WithTimeout(context.Background(), sealCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", "--", bundle)
	cmd.Env = []string{servicePath}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("codesign --verify --deep --strict: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

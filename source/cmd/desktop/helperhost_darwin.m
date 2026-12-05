#import <AppKit/AppKit.h>
#import <Security/Security.h>
#include <errno.h>
#include <limits.h>
#include <fcntl.h>
#include <libproc.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <unistd.h>
#include "shell_darwin.h"

// The helper host is an unsandboxed background app bundled at
// Contents/Helpers/AccessLayer Helpers.app (design 5.1). Access Layer asks
// macOS to open it, as it opens a browser, and starts no process itself
// (DA-17). It then holds one lease connection to the host's socket in this
// app's container, after macOS confirms that the peer runs exactly the
// bundled helper (design 5.2).

static NSURL *al_helper_app_url(void) {
    return [[[NSBundle mainBundle] bundleURL]
        URLByAppendingPathComponent:@"Contents/Helpers/AccessLayer Helpers.app" isDirectory:YES];
}

// al_drop_inherited_descriptors runs when the app's image loads, before the Go
// runtime or any app code opens a descriptor. It closes every inherited
// descriptor from 3 up and points a socket on descriptors 0 to 2 at
// /dev/null. A process that starts this binary with a connection to the
// helper host must not keep a way to speak on the app's behalf.
__attribute__((constructor)) static void al_drop_inherited_descriptors(void) {
    int size = proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, NULL, 0);
    struct proc_fdinfo *fds = size > 0 ? malloc((size_t)size) : NULL;
    if (fds) {
        size = proc_pidinfo(getpid(), PROC_PIDLISTFDS, 0, fds, size);
    }
    if (fds && size > 0) {
        int n = size / (int)sizeof(struct proc_fdinfo);
        for (int i = 0; i < n; i++) {
            if (fds[i].proc_fd > 2) {
                close(fds[i].proc_fd);
            }
        }
    } else {
        // proc_pidinfo failed: close every descriptor the table can hold.
        int max = getdtablesize();
        for (int fd = 3; fd < max; fd++) {
            close(fd);
        }
    }
    free(fds);
    for (int fd = 0; fd <= 2; fd++) {
        struct stat st;
        if (fstat(fd, &st) != 0 || !S_ISSOCK(st.st_mode)) {
            continue;
        }
        int null = open("/dev/null", O_RDWR);
        if (null < 0 || (null != fd && dup2(null, fd) < 0)) {
            close(fd);
        }
        if (null > 2 && null != fd) {
            close(null);
        }
    }
}

// al_open_helper_host asks macOS to open a new instance of the helper host
// and returns at once. Returns 1 once the request is made, or 0 and an error
// when this build has no helper host. The app then connects and waits for the
// host itself.
int al_open_helper_host(char **out_err) {
    @autoreleasepool {
        NSURL *app = al_helper_app_url();
        if (![[NSFileManager defaultManager] fileExistsAtPath:app.path]) {
            if (out_err) {
                *out_err = strdup("this build has no helper host");
            }
            return 0;
        }
        NSWorkspaceOpenConfiguration *cfg = [NSWorkspaceOpenConfiguration configuration];
        cfg.activates = NO;
        cfg.hides = YES;
        cfg.addsToRecentItems = NO;
        cfg.promptsUserIfNeeded = NO;
        // The host of an ended lease may still be stopping its services.
        cfg.createsNewApplicationInstance = YES;
        // macOS can need the main thread to deliver its answer, so nothing
        // waits for it here.
        [[NSWorkspace sharedWorkspace] openApplicationAtURL:app
                                              configuration:cfg
                                          completionHandler:^(NSRunningApplication *running, NSError *error) {
            if (error || !running) {
                NSLog(@"Access Layer: macOS did not open the helper host (code %ld)", (long)error.code);
            }
        }];
        return 1;
    }
}

// al_real_path returns the path of the file URL url with every link
// resolved, or nil.
static NSString *al_real_path(NSURL *url) {
    char buf[PATH_MAX];
    if (!url.fileURL || realpath(url.fileSystemRepresentation, buf) == NULL) {
        return nil;
    }
    return [NSString stringWithUTF8String:buf];
}

// al_bundled_helper gives the identity the host must have: the code directory
// hash and the real path of the helper app in this bundle. The bundled copy
// and all its nested code must pass a strict check first. It is computed once
// per launch, and nil means no peer can be trusted.
static void al_bundled_helper(NSData **out_cdhash, NSString **out_path) {
    static NSData *hash;
    static NSString *path;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        NSString *real = al_real_path(al_helper_app_url());
        if (real == nil) {
            return;
        }
        SecStaticCodeRef sc = NULL;
        if (SecStaticCodeCreateWithPath((__bridge CFURLRef)[NSURL fileURLWithPath:real isDirectory:YES], kSecCSDefaultFlags, &sc) != errSecSuccess) {
            return;
        }
        if (SecStaticCodeCheckValidity(sc, kSecCSCheckNestedCode | kSecCSStrictValidate, NULL) == errSecSuccess) {
            CFDictionaryRef info = NULL;
            if (SecCodeCopySigningInformation(sc, kSecCSDefaultFlags, &info) == errSecSuccess && info) {
                NSData *unique = ((__bridge NSDictionary *)info)[(__bridge id)kSecCodeInfoUnique];
                if (unique.length > 0) {
                    hash = [unique copy];
                    path = real;
                }
                CFRelease(info);
            }
        }
        CFRelease(sc);
    });
    *out_cdhash = hash;
    *out_path = path;
}

// al_peer_matches asks macOS whether the process at the other end of fd has
// a valid signature whose code directory hash equals want, and runs from the
// bundle, or the program when it has no bundle, at the real path want_path.
// The hash names the code and not the bundle around it, so a copy of the app
// runs a host with the bundled helper's hash from another place.
static int al_peer_matches(int fd, NSData *want, NSString *want_path) {
    if (want.length == 0 || want_path.length == 0) {
        return 0;
    }
    audit_token_t tok;
    socklen_t len = sizeof tok;
    if (getsockopt(fd, SOL_LOCAL, LOCAL_PEERTOKEN, &tok, &len) != 0 || len != sizeof tok) {
        return 0;
    }
    NSData *tokData = [NSData dataWithBytes:&tok length:sizeof tok];
    SecCodeRef code = NULL;
    if (SecCodeCopyGuestWithAttributes(NULL, (__bridge CFDictionaryRef)@{(__bridge id)kSecGuestAttributeAudit: tokData},
                                       kSecCSDefaultFlags, &code) != errSecSuccess) {
        return 0;
    }
    int ok = 0;
    if (SecCodeCheckValidity(code, kSecCSDefaultFlags, NULL) == errSecSuccess) {
        CFDictionaryRef info = NULL;
        if (SecCodeCopySigningInformation(code, kSecCSDefaultFlags, &info) == errSecSuccess && info) {
            NSData *got = ((__bridge NSDictionary *)info)[(__bridge id)kSecCodeInfoUnique];
            ok = got != nil && [got isEqualToData:want];
            CFRelease(info);
        }
    }
    if (ok) {
        CFURLRef url = NULL;
        ok = 0;
        if (SecCodeCopyPath(code, kSecCSDefaultFlags, &url) == errSecSuccess && url) {
            NSString *real = al_real_path((__bridge NSURL *)url);
            ok = real != nil && [real isEqualToString:want_path];
            CFRelease(url);
        }
    }
    CFRelease(code);
    return ok;
}

// al_peer_is_bundled_helper reports whether the peer of fd is the helper app
// in this bundle.
static int al_peer_is_bundled_helper(int fd) {
    NSData *want = nil;
    NSString *path = nil;
    al_bundled_helper(&want, &path);
    return al_peer_matches(fd, want, path);
}

// al_peer_matches_identity is al_peer_matches for a caller that holds the
// expected hash and real path, such as a test.
int al_peer_matches_identity(int fd, const void *want, size_t want_len, const char *want_path) {
    @autoreleasepool {
        if (want == NULL || want_path == NULL) {
            return 0;
        }
        return al_peer_matches(fd, [NSData dataWithBytes:want length:want_len], [NSString stringWithUTF8String:want_path]);
    }
}

// al_helper_host_connect connects to the host's socket at sock_path. It
// returns 0 and a non-blocking descriptor with SO_NOSIGPIPE in *out_fd only
// when macOS confirms the peer is the bundled helper. Otherwise it returns 1
// when no host listens, 2 when the peer is not the bundled helper (nothing is
// sent to it), or 3 on any other failure, with *out_err.
int al_helper_host_connect(const char *sock_path, int *out_fd, char **out_err) {
    @autoreleasepool {
        struct sockaddr_un addr;
        memset(&addr, 0, sizeof addr);
        addr.sun_family = AF_UNIX;
        if (strlcpy(addr.sun_path, sock_path, sizeof addr.sun_path) >= sizeof addr.sun_path) {
            if (out_err) {
                *out_err = strdup("the helper host socket path is too long");
            }
            return 3;
        }
        int fd = socket(AF_UNIX, SOCK_STREAM, 0);
        if (fd < 0) {
            if (out_err) {
                *out_err = strdup(strerror(errno));
            }
            return 3;
        }
        int nosig = 1;
        if (fcntl(fd, F_SETFD, FD_CLOEXEC) != 0 ||
            setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &nosig, sizeof nosig) != 0) {
            int e = errno;
            close(fd);
            if (out_err) {
                *out_err = strdup(strerror(e));
            }
            return 3;
        }
        if (connect(fd, (struct sockaddr *)&addr, sizeof addr) != 0) {
            int e = errno;
            close(fd);
            if (e == ENOENT || e == ECONNREFUSED) {
                return 1;
            }
            if (out_err) {
                *out_err = strdup(strerror(e));
            }
            return 3;
        }
        if (!al_peer_is_bundled_helper(fd)) {
            close(fd);
            return 2;
        }
        int flags = fcntl(fd, F_GETFL);
        if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) != 0) {
            int e = errno;
            close(fd);
            if (out_err) {
                *out_err = strdup(strerror(e));
            }
            return 3;
        }
        *out_fd = fd;
        return 0;
    }
}

#ifdef AL_GATE
// Gate only: 1 when the bundled helper app and all its nested code pass the
// strict static check that the app makes before it trusts any peer.
int al_probe_helper_nested_signature(void) {
    NSData *want = nil;
    NSString *path = nil;
    al_bundled_helper(&want, &path);
    return want.length > 0;
}
#endif

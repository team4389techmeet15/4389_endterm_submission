#import <Foundation/Foundation.h>
#import <Security/Security.h>
#include <stdlib.h>
#include <string.h>

#import "keychain_darwin.h"

static int map_osstatus(OSStatus status) {
    switch (status) {
        case errSecSuccess:
            return AL_KC_OK;
        case errSecItemNotFound:
            return AL_KC_NOT_FOUND;
        case errSecInteractionNotAllowed:
        case errSecNoSuchKeychain:
            return AL_KC_LOCKED;
        case errSecUserCanceled:
        case errSecAuthFailed:
            return AL_KC_USER_DENIED;
        default:
            return AL_KC_UNAVAILABLE;
    }
}

static NSMutableDictionary *base_query(NSString *service, NSString *account) {
    NSMutableDictionary *q = [NSMutableDictionary dictionary];
    q[(__bridge id)kSecClass] = (__bridge id)kSecClassGenericPassword;
    q[(__bridge id)kSecAttrService] = service;
    q[(__bridge id)kSecAttrAccount] = account;
    // File-based Keychain (DA-08): works with ad-hoc signed macOS builds and App Sandbox.
    q[(__bridge id)kSecUseDataProtectionKeychain] = (__bridge id)kCFBooleanFalse;
    return q;
}

int al_kc_read_blob(
    const char *service,
    const char *account,
    unsigned char **out_bytes,
    size_t *out_len,
    int32_t *out_osstatus
) {
    @autoreleasepool {
        if (out_bytes) *out_bytes = NULL;
        if (out_len) *out_len = 0;
        if (out_osstatus) *out_osstatus = 0;

        if (!service || !account || service[0] == '\0' || account[0] == '\0') {
            return AL_KC_UNAVAILABLE;
        }
        NSString *nsService = [NSString stringWithUTF8String:service];
        NSString *nsAccount = [NSString stringWithUTF8String:account];
        if (!nsService || !nsAccount) {
            return AL_KC_UNAVAILABLE;
        }

        NSMutableDictionary *q = base_query(nsService, nsAccount);
        q[(__bridge id)kSecReturnData] = (__bridge id)kCFBooleanTrue;
        q[(__bridge id)kSecMatchLimit] = (__bridge id)kSecMatchLimitOne;

        CFTypeRef result = NULL;
        OSStatus status = SecItemCopyMatching((__bridge CFDictionaryRef)q, &result);
        if (out_osstatus) *out_osstatus = (int32_t)status;
        if (status != errSecSuccess) {
            if (result) CFRelease(result);
            return map_osstatus(status);
        }

        NS_VALID_UNTIL_END_OF_SCOPE NSData *data = (__bridge_transfer NSData *)result;
        if (![data isKindOfClass:[NSData class]]) {
            return AL_KC_UNAVAILABLE;
        }
        if (data.length == 0) {
            return AL_KC_OK;
        }
        unsigned char *buf = (unsigned char *)malloc(data.length);
        if (!buf) {
            return AL_KC_UNAVAILABLE;
        }
        memcpy(buf, data.bytes, data.length);
        if (out_bytes) *out_bytes = buf;
        else {
            memset_s(buf, data.length, 0, data.length);
            free(buf);
        }
        if (out_len) *out_len = data.length;
        return AL_KC_OK;
    }
}

int al_kc_write_blob(
    const char *service,
    const char *account,
    const unsigned char *bytes,
    size_t len,
    int32_t *out_osstatus
) {
    @autoreleasepool {
        if (out_osstatus) *out_osstatus = 0;
        if (!service || !account || service[0] == '\0' || account[0] == '\0') {
            return AL_KC_UNAVAILABLE;
        }
        NSString *nsService = [NSString stringWithUTF8String:service];
        NSString *nsAccount = [NSString stringWithUTF8String:account];
        if (!nsService || !nsAccount) {
            return AL_KC_UNAVAILABLE;
        }

        NSMutableData *valData = (bytes && len > 0)
            ? [NSMutableData dataWithBytes:bytes length:len]
            : [NSMutableData data];

        // Update existing physical item first so ACL grants are preserved without creating duplicates.
        NSMutableDictionary *query = base_query(nsService, nsAccount);
        NSDictionary *updateAttrs = @{
            (__bridge id)kSecValueData: valData,
        };
        OSStatus status = SecItemUpdate((__bridge CFDictionaryRef)query, (__bridge CFDictionaryRef)updateAttrs);
        if (status == errSecItemNotFound) {
            NSMutableDictionary *addAttrs = base_query(nsService, nsAccount);
            addAttrs[(__bridge id)kSecValueData] = valData;
            addAttrs[(__bridge id)kSecAttrLabel] = @"Access Layer Credentials";
            status = SecItemAdd((__bridge CFDictionaryRef)addAttrs, NULL);
        }
        if (valData.length > 0 && valData.mutableBytes != NULL) {
            memset_s(valData.mutableBytes, valData.length, 0, valData.length);
        }
        if (out_osstatus) *out_osstatus = (int32_t)status;
        return map_osstatus(status);
    }
}

int al_kc_delete_blob(
    const char *service,
    const char *account,
    int32_t *out_osstatus
) {
    @autoreleasepool {
        if (out_osstatus) *out_osstatus = 0;
        if (!service || !account || service[0] == '\0' || account[0] == '\0') {
            return AL_KC_UNAVAILABLE;
        }
        NSString *nsService = [NSString stringWithUTF8String:service];
        NSString *nsAccount = [NSString stringWithUTF8String:account];
        if (!nsService || !nsAccount) {
            return AL_KC_UNAVAILABLE;
        }
        NSMutableDictionary *query = base_query(nsService, nsAccount);
        OSStatus status = SecItemDelete((__bridge CFDictionaryRef)query);
        if (out_osstatus) *out_osstatus = (int32_t)status;
        if (status == errSecItemNotFound) {
            return AL_KC_OK;
        }
        return map_osstatus(status);
    }
}

void al_kc_wipe_and_free(unsigned char *buf, size_t len) {
    if (!buf) {
        return;
    }
    if (len > 0) {
        memset_s(buf, len, 0, len);
    }
    free(buf);
}

#ifndef AL_KEYCHAIN_LINUX_H
#define AL_KEYCHAIN_LINUX_H

#include <stddef.h>
#include <stdint.h>

// Status codes returned to Go so the libsecret error mapping stays explicit.
#define AL_KC_OK             0
#define AL_KC_NOT_FOUND      1
#define AL_KC_LOCKED         2
#define AL_KC_USER_DENIED    3
#define AL_KC_UNAVAILABLE    4

// out_osstatus carries the GError code (0 when none) for diagnostics.
int al_kc_read_blob(const char *service, const char *account,
                    unsigned char **out_bytes, size_t *out_len, int32_t *out_osstatus);
int al_kc_write_blob(const char *service, const char *account,
                     const unsigned char *bytes, size_t len, int32_t *out_osstatus);
int al_kc_delete_blob(const char *service, const char *account, int32_t *out_osstatus);
void al_kc_wipe_and_free(unsigned char *buf, size_t len);

#endif

// Secret Service (GNOME Keyring, KWallet, KeePassXC) adapter for the packed secret envelope.
// One item per (service, account); the password field holds the JSON envelope text.
#include <libsecret/secret.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

#include "keychain_linux.h"

static const SecretSchema kSchema = {
    "org.accesslayer.desktop.secrets",
    SECRET_SCHEMA_NONE,
    {
        {"service", SECRET_SCHEMA_ATTRIBUTE_STRING},
        {"account", SECRET_SCHEMA_ATTRIBUTE_STRING},
        {"NULL", 0},
    },
};

static GHashTable *attrs_for(const char *service, const char *account) {
    GHashTable *t = g_hash_table_new_full(g_str_hash, g_str_equal, g_free, g_free);
    g_hash_table_insert(t, g_strdup("service"), g_strdup(service));
    g_hash_table_insert(t, g_strdup("account"), g_strdup(account));
    return t;
}

static int map_error(GError *err, int32_t *out_osstatus) {
    if (out_osstatus) {
        *out_osstatus = err ? (int32_t)err->code : 0;
    }
    if (!err) {
        return AL_KC_OK;
    }
    if (g_error_matches(err, SECRET_ERROR, SECRET_ERROR_IS_LOCKED)) {
        return AL_KC_LOCKED;
    }
    if (g_error_matches(err, G_IO_ERROR, G_IO_ERROR_CANCELLED)) {
        return AL_KC_USER_DENIED; // the unlock or access prompt was dismissed
    }
    return AL_KC_UNAVAILABLE;
}

static int bad_args(const char *service, const char *account) {
    return !service || !account || service[0] == '\0' || account[0] == '\0';
}

int al_kc_read_blob(const char *service, const char *account,
                    unsigned char **out_bytes, size_t *out_len, int32_t *out_osstatus) {
    if (out_bytes) *out_bytes = NULL;
    if (out_len) *out_len = 0;
    if (out_osstatus) *out_osstatus = 0;
    if (bad_args(service, account)) {
        return AL_KC_UNAVAILABLE;
    }
    GHashTable *attrs = attrs_for(service, account);
    GError *err = NULL;
    gchar *pw = secret_password_lookupv_sync(&kSchema, attrs, NULL, &err);
    g_hash_table_unref(attrs);
    if (err) {
        int rc = map_error(err, out_osstatus);
        g_error_free(err);
        return rc;
    }
    if (!pw) {
        return AL_KC_NOT_FOUND;
    }
    size_t n = strlen(pw);
    unsigned char *copy = malloc(n ? n : 1);
    if (!copy) {
        secret_password_free(pw);
        return AL_KC_UNAVAILABLE;
    }
    memcpy(copy, pw, n);
    secret_password_free(pw); // wipes the libsecret copy
    if (out_bytes) *out_bytes = copy; else al_kc_wipe_and_free(copy, n);
    if (out_len) *out_len = n;
    return AL_KC_OK;
}

int al_kc_write_blob(const char *service, const char *account,
                     const unsigned char *bytes, size_t len, int32_t *out_osstatus) {
    if (out_osstatus) *out_osstatus = 0;
    if (bad_args(service, account) || (!bytes && len > 0)) {
        return AL_KC_UNAVAILABLE;
    }
    gchar *pw = g_strndup((const gchar *)bytes, len);
    GHashTable *attrs = attrs_for(service, account);
    GError *err = NULL;
    gboolean ok = secret_password_storev_sync(&kSchema, attrs, SECRET_COLLECTION_DEFAULT,
                                              "Access Layer secrets", pw, NULL, &err);
    g_hash_table_unref(attrs);
    explicit_bzero(pw, len);
    g_free(pw);
    if (err) {
        int rc = map_error(err, out_osstatus);
        g_error_free(err);
        return rc;
    }
    /* FALSE without an error is still a failed store: never report it as written (DA-08). */
    return ok ? AL_KC_OK : AL_KC_UNAVAILABLE;
}

int al_kc_delete_blob(const char *service, const char *account, int32_t *out_osstatus) {
    if (out_osstatus) *out_osstatus = 0;
    if (bad_args(service, account)) {
        return AL_KC_UNAVAILABLE;
    }
    GHashTable *attrs = attrs_for(service, account);
    GError *err = NULL;
    secret_password_clearv_sync(&kSchema, attrs, NULL, &err);
    g_hash_table_unref(attrs);
    if (err) {
        int rc = map_error(err, out_osstatus);
        g_error_free(err);
        return rc;
    }
    return AL_KC_OK;
}

void al_kc_wipe_and_free(unsigned char *buf, size_t len) {
    if (!buf) return;
    explicit_bzero(buf, len);
    free(buf);
}

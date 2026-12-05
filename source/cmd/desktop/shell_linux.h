#ifndef AL_SHELL_LINUX_H
#define AL_SHELL_LINUX_H

#include <stddef.h>
#include <stdint.h>

void al_run_app(const char *title, const char *initial_url, int dev_mode, int dev_port, int hidden_window);
void al_stop_app(void);
void al_ipc_reply(uint64_t reply_id, const char *json_bytes, size_t len);
void al_push_notice(const char *json_bytes, size_t len);

void al_confirm_dialog(
    uint64_t req_id,
    const char *title,
    const char *message,
    const char *detail,
    const char *confirm_label,
    const char *cancel_label,
    const char *alternative_label,
    int destructive,
    int sensitive
);

// Wipes a NUL-terminated string allocated with malloc (C.CString) before it is freed, so a
// dialog's secret text does not linger in freed C heap memory.
void al_free_cstring_wiped(char *p);

void al_secret_dialog(
    uint64_t req_id,
    const char *title,
    const char *message,
    const char *placeholder,
    const char *confirm_label,
    const char *cancel_label
);

void al_dismiss_dialog(uint64_t req_id);
// Opens the native file chooser for one PDF or image. Calls alGoPickDone with the file's
// name and bytes, or with status 0 on cancel, -1 when the file is larger than max_bytes.
void al_pick_document(uint64_t req_id, size_t max_bytes);
void al_save_receipt(uint64_t req_id, const char *name, const char *text);
void al_cancel_save_receipt(uint64_t req_id);
int al_write_receipt_pdf(const char *text, const char *path);
void al_fatal_alert(const char *title, const char *message);
int al_data_dir(char **out_path, char **out_err);
int al_list_browsers(char **out_json, size_t *out_len, char **out_err);
int al_open_external_url(const char *url_str, char **out_err);
int al_open_bridge_url(const char *bundle_id, const char *bridge_url, int activate, char **out_err);

int al_validate_script_origin(
    int is_main_frame,
    const char *protocol,
    const char *host,
    long port,
    int dev_mode,
    int dev_port
);

#endif

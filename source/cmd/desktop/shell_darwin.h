#ifndef AL_SHELL_DARWIN_H
#define AL_SHELL_DARWIN_H

#include <stddef.h>
#include <stdint.h>

void al_run_app(const char *title, const char *initial_url, int dev_mode, int dev_port, int hidden_window);
void al_stop_app(void);
void al_shell_focus_window(void);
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
// Opens the file panel for one PDF or image. Calls alGoPickDone with the file's name and
// bytes, or with status 0 on cancel, -1 when the file is larger than max_bytes.
void al_pick_document(uint64_t req_id, size_t max_bytes);
int al_open_receipt_pdf(const char *name, const char *text);
int al_open_receipt_doc(const char *name, const char *json);
void al_fatal_alert(const char *title, const char *message);
int al_data_dir(char **out_path, char **out_err);
int al_open_helper_host(char **out_err);
int al_helper_host_connect(const char *sock_path, int *out_fd, char **out_err);
int al_peer_matches_identity(int fd, const void *want, size_t want_len, const char *want_path);
int al_list_browsers(char **out_json, size_t *out_len, char **out_err);
int al_open_external_url(const char *url_str, char **out_err);
int al_open_bridge_url(const char *bundle_id, const char *bridge_url, int activate, char **out_err);
// Background Railgun engine (DA-54): a hidden WKWebView locked to the loopback /engine page.
int al_open_engine_page(const char *engine_url, char **out_err);
void al_close_engine_page(void);

int al_validate_script_origin(
    int is_main_frame,
    const char *protocol,
    const char *host,
    long port,
    int dev_mode,
    int dev_port
);

#ifdef AL_GATE
typedef struct {
    int nav_cancelled;
    int popup_blocked;
    int file_panel_blocked;
    int media_denied;
    int alert_suppressed;
    int confirm_suppressed;
    int prompt_suppressed;
    int ipc_rejected;
    int page_loaded;
    int inspectable;
    int persistent_store;
    int dragged_types_count;
    int network_block_list;
} ALSecurityStats;

void al_eval_js_async(uint64_t req_id, const char *script, int app_world);
void al_get_security_stats(ALSecurityStats *out_stats);
int al_probe_web_content_pid(void);
int al_probe_compile_dev_rules(int dev_port);
void al_probe_set_appearance(int mode);
int al_probe_snapshot(const char *path);
int al_probe_drag_rejection(void);
int al_send_edit_action(const char *selector_name);
int al_probe_file_panel_delegate(void);
int al_probe_popup_delegate(void);
int al_probe_js_dialogs_delegate(void);
int al_probe_context_menu_filter(void);
int al_probe_edit_menu_wiring(void);
int al_probe_helper_nested_signature(void);
#endif

#endif

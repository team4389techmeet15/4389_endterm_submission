// GTK3 + WebKitGTK 4.1 shell for Linux (DA-02). It mirrors shell_darwin.m: the same locked
// WebView, the same isolated script world, the same network block list, and the same C ABI
// declared in shell_linux.h. GTK is single-threaded, so every entry point that Go calls from a
// goroutine copies its arguments and runs on the GTK main thread through g_idle_add.
#include <gtk/gtk.h>
#include <webkit2/webkit2.h>
#include <glib/gstdio.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "shell_linux.h"
#include "shell_scripts_linux.h"
#include "_cgo_export.h"

#define AL_MAX_IPC_REQUEST_BYTES (256 * 1024)
#define AL_MAX_URL_BYTES 2048
#define AL_BRIDGE_PORT 42871
#define AL_APP_WORLD "accesslayer-app"

// script-src 'none': the page itself runs no script. The bundle is injected natively into an
// isolated script world, which page-world script cannot reach.
static const char *const kALStrictCSP =
    "default-src 'none'; "
    "script-src 'none'; "
    "style-src 'self'; "
    "img-src 'self'; "
    "font-src 'self'; "
    "connect-src 'none'; "
    "frame-src 'none'; "
    "object-src 'none'; "
    "base-uri 'none'; "
    "form-action 'none'; "
    "require-trusted-types-for 'script'; "
    "trusted-types 'none'";

typedef struct {
    char *title;
    char *initial_url;
    gboolean dev_mode;
    int dev_port;
    gboolean hidden_window;

    GtkWidget *window;
    GtkWidget *webview;
    WebKitUserContentManager *ucm;
    JSCContext *jsc;
    GHashTable *pending_replies; // guint64* -> WebKitScriptMessageReply*
    guint64 next_reply_id;
    gboolean initial_load_finished;
    guint64 load_gen;
    gint64 restart_times[4];
    int restart_count;
    gboolean terminated_notified;
} ALShell;

static ALShell gShell;
static GHashTable *gDialogs = NULL; // guint64* -> GtkWidget*

static const char *al_world(void) {
    return gShell.dev_mode ? NULL : AL_APP_WORLD;
}

static char *al_dup_or_default(const char *raw, const char *fallback) {
    if (!raw || raw[0] == '\0') {
        return fallback ? g_strdup(fallback) : NULL;
    }
    return g_strdup(raw);
}

static gboolean al_contains_control_chars(const char *s) {
    for (; *s; s++) {
        unsigned char c = (unsigned char)*s;
        if (c < 0x20 || c == 0x7F) {
            return TRUE;
        }
    }
    return FALSE;
}

static void al_set_err(char **out_err, const char *msg) {
    if (out_err) {
        *out_err = strdup(msg);
    }
}

int al_validate_script_origin(
    int is_main_frame,
    const char *protocol,
    const char *host,
    long port,
    int dev_mode,
    int dev_port
) {
    if (!is_main_frame || !protocol || !host) {
        return 0;
    }
    if (strcmp(protocol, "accesslayer") == 0 && strcmp(host, "app") == 0 && port == 0) {
        return 1;
    }
    if (dev_mode && dev_port > 0 && strcmp(protocol, "http") == 0 &&
        strcmp(host, "127.0.0.1") == 0 && port == (long)dev_port) {
        return 1;
    }
    return 0;
}

// True when uri is the app's own origin (or the Vite dev server in dev mode). With
// require_index set, only the start document is accepted.
static gboolean al_is_allowed_url(const char *uri, gboolean require_index) {
    if (!uri) {
        return FALSE;
    }
    GError *err = NULL;
    GUri *u = g_uri_parse(uri, G_URI_FLAGS_NONE, &err);
    if (!u) {
        g_clear_error(&err);
        return FALSE;
    }
    const char *scheme = g_uri_get_scheme(u);
    const char *host = g_uri_get_host(u);
    int port = g_uri_get_port(u);
    gboolean ok = FALSE;
    gboolean clean = g_uri_get_user(u) == NULL && g_uri_get_password(u) == NULL;
    if (clean && scheme && host &&
        al_validate_script_origin(1, scheme, host, port < 0 ? 0 : port,
                                  gShell.dev_mode, gShell.dev_port)) {
        ok = TRUE;
        if (require_index && strcmp(scheme, "accesslayer") == 0) {
            const char *path = g_uri_get_path(u);
            ok = g_uri_get_query(u) == NULL &&
                 (!path || path[0] == '\0' || strcmp(path, "/") == 0 || strcmp(path, "/index.html") == 0);
        }
    }
    g_uri_unref(u);
    return ok;
}

// ---------------------------------------------------------------------------------------
// accesslayer:// scheme handler

static void al_scheme_fail(WebKitURISchemeRequest *request, int code, const char *msg) {
    GError *err = g_error_new_literal(G_IO_ERROR, code, msg);
    webkit_uri_scheme_request_finish_error(request, err);
    g_error_free(err);
}

static void al_scheme_respond(WebKitURISchemeRequest *request, int status, const char *mime,
                              const char *body, size_t len, gboolean allow_origin) {
    SoupMessageHeaders *headers = soup_message_headers_new(SOUP_MESSAGE_HEADERS_RESPONSE);
    // set_http_headers replaces the whole header set, so the type must live in it. Without a
    // Content-Type WebKit ignores a stylesheet (it parses as zero rules) while HTML still loads.
    soup_message_headers_replace(headers, "Content-Type", mime);
    soup_message_headers_set_content_length(headers, (goffset)len);
    soup_message_headers_append(headers, "X-Content-Type-Options", "nosniff");
    soup_message_headers_append(headers, "Cache-Control", "no-store");
    soup_message_headers_append(headers, "Referrer-Policy", "no-referrer");
    soup_message_headers_append(headers, "Content-Security-Policy", kALStrictCSP);
    if (allow_origin) {
        soup_message_headers_append(headers, "Access-Control-Allow-Origin", "accesslayer://app");
    }
    GBytes *bytes = g_bytes_new(body, len);
    GInputStream *stream = g_memory_input_stream_new_from_bytes(bytes);
    g_bytes_unref(bytes);
    WebKitURISchemeResponse *resp = webkit_uri_scheme_response_new(stream, (gint64)len);
    g_object_unref(stream);
    webkit_uri_scheme_response_set_status(resp, (guint)status, NULL);
    webkit_uri_scheme_response_set_content_type(resp, mime);
    webkit_uri_scheme_response_set_http_headers(resp, headers); // takes ownership
    webkit_uri_scheme_request_finish_with_response(request, resp);
    g_object_unref(resp);
}

static void al_on_scheme_request(WebKitURISchemeRequest *request, gpointer user_data) {
    (void)user_data;
    const char *uri = webkit_uri_scheme_request_get_uri(request);
    GUri *u = uri ? g_uri_parse(uri, G_URI_FLAGS_NONE, NULL) : NULL;
    gboolean valid = u && g_strcmp0(g_uri_get_scheme(u), "accesslayer") == 0 &&
                     g_strcmp0(g_uri_get_host(u), "app") == 0 &&
                     (g_uri_get_port(u) <= 0) &&
                     g_uri_get_user(u) == NULL && g_uri_get_password(u) == NULL;
    if (!valid) {
        if (u) {
            g_uri_unref(u);
        }
        al_scheme_fail(request, G_IO_ERROR_INVALID_ARGUMENT, "unsupported url");
        return;
    }

    const char *method = webkit_uri_scheme_request_get_http_method(request);
    if (method && strcmp(method, "GET") != 0) {
        g_uri_unref(u);
        const char *msg = "method not allowed";
        al_scheme_respond(request, 405, "text/plain; charset=utf-8", msg, strlen(msg), FALSE);
        return;
    }

    const char *raw_path = g_uri_get_path(u);
    // g_uri_get_path is still percent-encoded; decode so %00 and %2e%2e reach the Go checks.
    char *path = g_uri_unescape_string(raw_path && raw_path[0] ? raw_path : "/index.html", NULL);
    g_uri_unref(u);
    if (!path) {
        al_scheme_fail(request, G_IO_ERROR_INVALID_ARGUMENT, "bad url");
        return;
    }

    char *body = NULL;
    size_t body_len = 0;
    char *mime = NULL;
    int status = 404;
    alGoServeAsset(path, &body, &body_len, &mime, &status);
    g_free(path);

    al_scheme_respond(request, status, mime ? mime : "text/plain; charset=utf-8",
                      body ? body : "", body ? body_len : 0, TRUE);
    free(body);
    free(mime);
}

// ---------------------------------------------------------------------------------------
// IPC

static gboolean al_on_script_message(WebKitUserContentManager *ucm, JSCValue *value,
                                     WebKitScriptMessageReply *reply, gpointer user_data) {
    (void)ucm;
    (void)user_data;
    // WebKitGTK does not tell the handler which frame posted the message. The app world has
    // no frames (frame creation is locked and navigation of subframes is cancelled), so the
    // main frame's committed URL must still be the app origin.
    if (!al_is_allowed_url(webkit_web_view_get_uri(WEBKIT_WEB_VIEW(gShell.webview)), FALSE)) {
        webkit_script_message_reply_return_error_message(reply, "forbidden origin or frame");
        return TRUE;
    }
    if (!jsc_value_is_string(value)) {
        webkit_script_message_reply_return_error_message(reply, "IPC payload must be a JSON string");
        return TRUE;
    }
    char *payload = jsc_value_to_string(value);
    size_t n = payload ? strlen(payload) : 0;
    if (n == 0 || n > AL_MAX_IPC_REQUEST_BYTES) {
        g_free(payload);
        webkit_script_message_reply_return_error_message(reply, "IPC payload size out of bounds");
        return TRUE;
    }
    guint64 id = gShell.next_reply_id++;
    guint64 *key = g_new(guint64, 1);
    *key = id;
    g_hash_table_insert(gShell.pending_replies, key, webkit_script_message_reply_ref(reply));
    alGoDispatchIPC(id, payload, n);
    g_free(payload);
    return TRUE;
}

typedef struct {
    guint64 id;
    char *data;
} ALReplyJob;

static gboolean al_reply_idle(gpointer p) {
    ALReplyJob *job = p;
    WebKitScriptMessageReply *reply = g_hash_table_lookup(gShell.pending_replies, &job->id);
    if (reply) {
        webkit_script_message_reply_ref(reply);
        g_hash_table_remove(gShell.pending_replies, &job->id);
        if (g_utf8_validate(job->data, -1, NULL)) {
            JSCValue *v = jsc_value_new_string(gShell.jsc, job->data);
            webkit_script_message_reply_return_value(reply, v);
            g_object_unref(v);
        } else {
            webkit_script_message_reply_return_error_message(reply, "invalid utf8");
        }
        webkit_script_message_reply_unref(reply);
    }
    g_free(job->data);
    g_free(job);
    return G_SOURCE_REMOVE;
}

void al_ipc_reply(uint64_t reply_id, const char *json_bytes, size_t len) {
    ALReplyJob *job = g_new0(ALReplyJob, 1);
    job->id = reply_id;
    job->data = g_strndup(json_bytes, len);
    g_idle_add(al_reply_idle, job);
}

static void al_fail_pending_replies(const char *msg) {
    GHashTableIter it;
    gpointer k, v;
    g_hash_table_iter_init(&it, gShell.pending_replies);
    while (g_hash_table_iter_next(&it, &k, &v)) {
        webkit_script_message_reply_return_error_message(v, msg);
    }
    g_hash_table_remove_all(gShell.pending_replies);
}

static gboolean al_notice_idle(gpointer p) {
    char *json = p;
    if (gShell.webview) {
        // json comes from Go's encoding/json over typed notices, so it is a plain data literal.
        char *script = g_strdup_printf(
            "(function (notice) {"
            "if (typeof window.__alReceiveNotice === 'function') { window.__alReceiveNotice(notice); }"
            "else { (window.__alPendingNotices = window.__alPendingNotices || []).push(notice); }"
            "})(%s);", json);
        webkit_web_view_evaluate_javascript(WEBKIT_WEB_VIEW(gShell.webview), script, -1,
                                            al_world(), NULL, NULL, NULL, NULL);
        g_free(script);
    }
    g_free(json);
    return G_SOURCE_REMOVE;
}

void al_push_notice(const char *json_bytes, size_t len) {
    if (!json_bytes || len == 0) {
        return;
    }
    g_idle_add(al_notice_idle, g_strndup(json_bytes, len));
}

// ---------------------------------------------------------------------------------------
// Navigation, dialogs and permissions inside the WebView (all denied)

static void al_load_start_url(void) {
    webkit_web_view_load_uri(WEBKIT_WEB_VIEW(gShell.webview), gShell.initial_url);
}

static gboolean al_on_decide_policy(WebKitWebView *view, WebKitPolicyDecision *decision,
                                    WebKitPolicyDecisionType type, gpointer user_data) {
    (void)view;
    (void)user_data;
    if (type == WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION) {
        WebKitNavigationPolicyDecision *nav = WEBKIT_NAVIGATION_POLICY_DECISION(decision);
        WebKitNavigationAction *action = webkit_navigation_policy_decision_get_navigation_action(nav);
        WebKitURIRequest *req = webkit_navigation_action_get_request(action);
        WebKitNavigationType nt = webkit_navigation_action_get_navigation_type(action);
        // A named target frame is never the main frame.
        gboolean is_main = webkit_navigation_policy_decision_get_frame_name(nav) == NULL;
        if (is_main && al_is_allowed_url(webkit_uri_request_get_uri(req), TRUE)) {
            gboolean ok;
            if (!gShell.dev_mode) {
                ok = !gShell.initial_load_finished && nt == WEBKIT_NAVIGATION_TYPE_OTHER;
            } else {
                ok = nt == WEBKIT_NAVIGATION_TYPE_OTHER || nt == WEBKIT_NAVIGATION_TYPE_RELOAD;
            }
            if (ok) {
                webkit_policy_decision_use(decision);
                return TRUE;
            }
        }
        webkit_policy_decision_ignore(decision);
        return TRUE;
    }
    if (type == WEBKIT_POLICY_DECISION_TYPE_RESPONSE) {
        WebKitResponsePolicyDecision *rp = WEBKIT_RESPONSE_POLICY_DECISION(decision);
        WebKitURIResponse *resp = webkit_response_policy_decision_get_response(rp);
        gboolean allow_load = gShell.dev_mode || !gShell.initial_load_finished;
        if (allow_load && al_is_allowed_url(webkit_uri_response_get_uri(resp), FALSE)) {
            webkit_policy_decision_use(decision);
        } else {
            webkit_policy_decision_ignore(decision);
        }
        return TRUE;
    }
    // NEW_WINDOW_ACTION and anything unknown.
    webkit_policy_decision_ignore(decision);
    return TRUE;
}

static GtkWidget *al_on_create(WebKitWebView *view, WebKitNavigationAction *action, gpointer d) {
    (void)view; (void)action; (void)d;
    return NULL;
}

static gboolean al_on_permission(WebKitWebView *view, WebKitPermissionRequest *req, gpointer d) {
    (void)view; (void)d;
    webkit_permission_request_deny(req);
    return TRUE;
}

static gboolean al_on_file_chooser(WebKitWebView *view, WebKitFileChooserRequest *req, gpointer d) {
    (void)view; (void)d;
    webkit_file_chooser_request_cancel(req);
    return TRUE;
}

static gboolean al_on_script_dialog(WebKitWebView *view, WebKitScriptDialog *dialog, gpointer d) {
    (void)view; (void)d;
    switch (webkit_script_dialog_get_dialog_type(dialog)) {
    case WEBKIT_SCRIPT_DIALOG_CONFIRM:
    case WEBKIT_SCRIPT_DIALOG_BEFORE_UNLOAD_CONFIRM:
        webkit_script_dialog_confirm_set_confirmed(dialog, FALSE);
        break;
    case WEBKIT_SCRIPT_DIALOG_PROMPT:
        webkit_script_dialog_prompt_set_text(dialog, NULL);
        break;
    default:
        break;
    }
    return TRUE; // handled: no native dialog is shown
}

static gboolean al_on_context_menu(WebKitWebView *view, WebKitContextMenu *menu,
                                   GdkEvent *event, WebKitHitTestResult *hit, gpointer d) {
    (void)view; (void)event; (void)hit; (void)d;
    GList *items = g_list_copy(webkit_context_menu_get_items(menu));
    for (GList *l = items; l; l = l->next) {
        WebKitContextMenuItem *item = l->data;
        switch (webkit_context_menu_item_get_stock_action(item)) {
        case WEBKIT_CONTEXT_MENU_ACTION_CUT:
        case WEBKIT_CONTEXT_MENU_ACTION_COPY:
        case WEBKIT_CONTEXT_MENU_ACTION_PASTE:
        case WEBKIT_CONTEXT_MENU_ACTION_PASTE_AS_PLAIN_TEXT:
        case WEBKIT_CONTEXT_MENU_ACTION_SELECT_ALL:
        case WEBKIT_CONTEXT_MENU_ACTION_DELETE:
            break;
        default:
            webkit_context_menu_remove(menu, item);
        }
    }
    g_list_free(items);
    return webkit_context_menu_get_n_items(menu) == 0 ? TRUE : FALSE;
}

static gboolean al_on_drag_reject(GtkWidget *w, GdkDragContext *ctx, gint x, gint y, guint time, gpointer d) {
    (void)w; (void)x; (void)y; (void)d;
    gdk_drag_status(ctx, 0, time);
    return TRUE;
}

// Older WebKit may ignore require-trusted-types-for. Probe the real page and app worlds once
// per load and report to Go, retrying once on evaluation error before failing closed (TOB-34),
// matching the macOS shell.
typedef struct {
    gboolean page_ok;
    int attempt;
    guint64 gen;
} ALProbeState;

static void al_probe_start(WebKitWebView *view, int attempt, guint64 gen);

static gboolean al_js_bool(GAsyncResult *res, WebKitWebView *view, gboolean *out) {
    GError *err = NULL;
    JSCValue *v = webkit_web_view_evaluate_javascript_finish(view, res, &err);
    if (!v) {
        g_clear_error(&err);
        return FALSE;
    }
    *out = jsc_value_is_boolean(v) && jsc_value_to_boolean(v);
    g_object_unref(v);
    return TRUE;
}

static const char *al_probe_script(void) {
    static char *wrapped = NULL;
    if (!wrapped) {
        wrapped = g_strdup_printf("(function () { %s })()", kALSinkProbeScript);
    }
    return wrapped;
}

static gboolean al_probe_retry_timeout(gpointer data) {
    ALProbeState *st = data;
    if (gShell.initial_load_finished && gShell.load_gen == st->gen && gShell.webview) {
        al_probe_start(WEBKIT_WEB_VIEW(gShell.webview), st->attempt, st->gen);
    }
    g_free(st);
    return G_SOURCE_REMOVE;
}

static gboolean al_probe_fail_idle(gpointer data) {
    ALProbeState *st = data;
    if (gShell.initial_load_finished && gShell.load_gen == st->gen) {
        alGoTrustedTypesResult(0);
    }
    g_free(st);
    return G_SOURCE_REMOVE;
}

static void al_probe_failed(int attempt, guint64 gen) {
    if (!gShell.initial_load_finished || gShell.load_gen != gen) {
        return; // A crash reload is under way or already replaced this load.
    }
    ALProbeState *next = g_new0(ALProbeState, 1);
    next->attempt = attempt + 1;
    next->gen = gen;
    if (attempt == 0) {
        g_timeout_add(500, al_probe_retry_timeout, next);
        return;
    }
    // Wait one main-loop turn so a concurrent web-process termination can clear initial_load_finished.
    g_idle_add(al_probe_fail_idle, next);
}

static void al_probe_app_done(GObject *src, GAsyncResult *res, gpointer data) {
    ALProbeState *st = data;
    gboolean app_ok = FALSE;
    if (!al_js_bool(res, WEBKIT_WEB_VIEW(src), &app_ok)) {
        int attempt = st->attempt;
        guint64 gen = st->gen;
        g_free(st);
        al_probe_failed(attempt, gen);
        return;
    }
    if (gShell.initial_load_finished && gShell.load_gen == st->gen) {
        alGoTrustedTypesResult(app_ok ? (st->page_ok ? 1 : 2) : 0);
    }
    g_free(st);
}

static void al_probe_page_done(GObject *src, GAsyncResult *res, gpointer data) {
    ALProbeState *st = data;
    gboolean page_ok = FALSE;
    if (!al_js_bool(res, WEBKIT_WEB_VIEW(src), &page_ok)) {
        int attempt = st->attempt;
        guint64 gen = st->gen;
        g_free(st);
        al_probe_failed(attempt, gen);
        return;
    }
    st->page_ok = page_ok;
    webkit_web_view_evaluate_javascript(WEBKIT_WEB_VIEW(src), al_probe_script(), -1,
                                        al_world(), NULL, NULL, al_probe_app_done, st);
}

static void al_probe_start(WebKitWebView *view, int attempt, guint64 gen) {
    ALProbeState *st = g_new0(ALProbeState, 1);
    st->attempt = attempt;
    st->gen = gen;
    webkit_web_view_evaluate_javascript(view, al_probe_script(), -1, NULL, NULL, NULL,
                                        al_probe_page_done, st);
}

static void al_on_load_changed(WebKitWebView *view, WebKitLoadEvent ev, gpointer d) {
    (void)d;
    if (ev != WEBKIT_LOAD_FINISHED) {
        return;
    }
    gShell.initial_load_finished = TRUE;
    gShell.load_gen++;
    if (!gShell.dev_mode) {
        al_probe_start(view, 0, gShell.load_gen);
    }
}

static void al_on_web_process_terminated(WebKitWebView *view, WebKitWebProcessTerminationReason reason, gpointer d) {
    (void)view; (void)reason; (void)d;
    // A crashed WebContent process leaves a blank window. Fail every pending IPC reply,
    // reopen the initial-load gate, and reload the fixed start URL natively.
    al_fail_pending_replies("web content process restarted");
    gShell.initial_load_finished = FALSE;
    gShell.load_gen++;
    gint64 now = g_get_monotonic_time();
    gint64 recent[4];
    int n = 0;
    for (int i = 0; i < gShell.restart_count; i++) {
        if (now - gShell.restart_times[i] < 60 * G_USEC_PER_SEC && n < 3) {
            recent[n++] = gShell.restart_times[i];
        }
    }
    recent[n++] = now;
    memcpy(gShell.restart_times, recent, sizeof(recent));
    gShell.restart_count = n;
    if (n > 3) {
        alGoWebContentCrashLoop();
        return;
    }
    alGoOnWebContentRestart();
    al_load_start_url();
}

// ---------------------------------------------------------------------------------------
// Network block list (content filter): block everything except the app scheme.

static char *al_network_rules(int dev_port) {
    GString *rules = g_string_new(
        "[{\"trigger\":{\"url-filter\":\".*\"},\"action\":{\"type\":\"block\"}},"
        "{\"trigger\":{\"url-filter\":\"^accesslayer://app/\"},\"action\":{\"type\":\"ignore-previous-rules\"}}");
    if (dev_port > 0) {
        const char *schemes[] = {"http", "ws"};
        for (int i = 0; i < 2; i++) {
            g_string_append_printf(rules,
                ",{\"trigger\":{\"url-filter\":\"^%s://127\\\\.0\\\\.0\\\\.1:%d/\"},\"action\":{\"type\":\"ignore-previous-rules\"}}",
                schemes[i], dev_port);
        }
    }
    g_string_append(rules, "]");
    return g_string_free(rules, FALSE);
}

static void al_filter_saved(GObject *src, GAsyncResult *res, gpointer data) {
    (void)data;
    GError *err = NULL;
    WebKitUserContentFilter *filter =
        webkit_user_content_filter_store_save_finish(WEBKIT_USER_CONTENT_FILTER_STORE(src), res, &err);
    if (!filter) {
        g_clear_error(&err);
        alGoNetworkBlockListFailed();
        return;
    }
    webkit_user_content_manager_add_filter(gShell.ucm, filter);
    webkit_user_content_filter_unref(filter);
    al_load_start_url();
}

static void al_install_network_block_then_load(void) {
    char *dir = g_build_filename(g_get_user_cache_dir(), "AccessLayer", "filters", NULL);
    if (g_mkdir_with_parents(dir, 0700) != 0) {
        g_free(dir);
        alGoNetworkBlockListFailed();
        return;
    }
    WebKitUserContentFilterStore *store = webkit_user_content_filter_store_new(dir);
    g_free(dir);
    char *rules = al_network_rules(gShell.dev_mode ? gShell.dev_port : 0);
    GBytes *bytes = g_bytes_new_take(rules, strlen(rules));
    webkit_user_content_filter_store_save(store, "accesslayer-network-block", bytes, NULL,
                                          al_filter_saved, NULL);
    g_bytes_unref(bytes);
    // The store is kept alive by the pending async operation.
    g_object_unref(store);
}

// ---------------------------------------------------------------------------------------
// Window and app lifecycle

static void al_notify_terminate_once(void) {
    if (!gShell.terminated_notified) {
        gShell.terminated_notified = TRUE;
        alGoOnAppWillTerminate();
    }
}

static void al_on_window_destroy(GtkWidget *w, gpointer d) {
    (void)w; (void)d;
    gtk_main_quit();
}

static void al_add_script(const char *source, WebKitUserContentInjectedFrames frames,
                          WebKitUserScriptInjectionTime when, const char *world) {
    // The named-world constructor rejects a NULL name; the page world uses the plain one.
    WebKitUserScript *s = world
        ? webkit_user_script_new_for_world(source, frames, when, world, NULL, NULL)
        : webkit_user_script_new(source, frames, when, NULL, NULL);
    webkit_user_content_manager_add_script(gShell.ucm, s);
    webkit_user_script_unref(s);
}

static void al_build_window(void) {
    WebKitWebContext *ctx = webkit_web_context_new_ephemeral();
    webkit_web_context_register_uri_scheme(ctx, "accesslayer", al_on_scheme_request, NULL, NULL);
    WebKitSecurityManager *sec = webkit_web_context_get_security_manager(ctx);
    webkit_security_manager_register_uri_scheme_as_secure(sec, "accesslayer");
    webkit_security_manager_register_uri_scheme_as_cors_enabled(sec, "accesslayer");

    gShell.ucm = webkit_user_content_manager_new();
    gShell.jsc = jsc_context_new();
    gShell.pending_replies = g_hash_table_new_full(g_int64_hash, g_int64_equal, g_free,
                                                   (GDestroyNotify)webkit_script_message_reply_unref);

    if (!gShell.dev_mode) {
        char *js = NULL;
        size_t js_len = 0;
        char *mime = NULL;
        int js_status = 0;
        alGoServeAsset("/app.js", &js, &js_len, &mime, &js_status);
        free(mime);
        if (js_status != 200 || !js || js_len == 0) {
            free(js);
            alGoBundleUnavailable();
            return;
        }
        al_add_script(kALSinkLockScript, WEBKIT_USER_CONTENT_INJECT_ALL_FRAMES,
                      WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, AL_APP_WORLD);
        char *bundle = g_strndup(js, js_len);
        free(js);
        al_add_script(bundle, WEBKIT_USER_CONTENT_INJECT_TOP_FRAME,
                      WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_END, AL_APP_WORLD);
        g_free(bundle);
        al_add_script(kALWebRTCLockScript, WEBKIT_USER_CONTENT_INJECT_ALL_FRAMES,
                      WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, AL_APP_WORLD);
    }
    // Page world (NULL world name) always gets the WebRTC lock as defense in depth.
    al_add_script(kALWebRTCLockScript, WEBKIT_USER_CONTENT_INJECT_ALL_FRAMES,
                  WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, NULL);

    g_signal_connect(gShell.ucm, "script-message-with-reply-received::api",
                     G_CALLBACK(al_on_script_message), NULL);
    if (!webkit_user_content_manager_register_script_message_handler_with_reply(gShell.ucm, "api", al_world())) {
        alGoBundleUnavailable();
        return;
    }

    WebKitSettings *settings = webkit_settings_new();
    webkit_settings_set_enable_javascript(settings, TRUE);
    webkit_settings_set_javascript_can_open_windows_automatically(settings, FALSE);
    webkit_settings_set_enable_developer_extras(settings, gShell.dev_mode);
    webkit_settings_set_enable_webrtc(settings, FALSE);
    webkit_settings_set_enable_media_stream(settings, FALSE);
    webkit_settings_set_enable_mediasource(settings, FALSE);
    // The bundled Verity card uses WebGL; the isolated world and egress locks still apply.
    webkit_settings_set_enable_webgl(settings, TRUE);
    webkit_settings_set_enable_html5_database(settings, FALSE);
    webkit_settings_set_enable_html5_local_storage(settings, FALSE);
    webkit_settings_set_enable_offline_web_application_cache(settings, FALSE);
    webkit_settings_set_enable_site_specific_quirks(settings, FALSE);
    webkit_settings_set_enable_back_forward_navigation_gestures(settings, FALSE);
    webkit_settings_set_allow_file_access_from_file_urls(settings, FALSE);
    webkit_settings_set_allow_universal_access_from_file_urls(settings, FALSE);
    webkit_settings_set_enable_write_console_messages_to_stdout(settings, FALSE);
    webkit_settings_set_enable_hyperlink_auditing(settings, FALSE);

    gShell.webview = g_object_new(WEBKIT_TYPE_WEB_VIEW,
                                  "web-context", ctx,
                                  "user-content-manager", gShell.ucm,
                                  "settings", settings,
                                  NULL);
    g_object_unref(settings);
    g_object_unref(ctx);
    g_object_ref_sink(gShell.webview);

    g_signal_connect(gShell.webview, "decide-policy", G_CALLBACK(al_on_decide_policy), NULL);
    g_signal_connect(gShell.webview, "create", G_CALLBACK(al_on_create), NULL);
    g_signal_connect(gShell.webview, "permission-request", G_CALLBACK(al_on_permission), NULL);
    g_signal_connect(gShell.webview, "run-file-chooser", G_CALLBACK(al_on_file_chooser), NULL);
    g_signal_connect(gShell.webview, "script-dialog", G_CALLBACK(al_on_script_dialog), NULL);
    g_signal_connect(gShell.webview, "context-menu", G_CALLBACK(al_on_context_menu), NULL);
    g_signal_connect(gShell.webview, "load-changed", G_CALLBACK(al_on_load_changed), NULL);
    g_signal_connect(gShell.webview, "web-process-terminated", G_CALLBACK(al_on_web_process_terminated), NULL);
    g_signal_connect(gShell.webview, "drag-motion", G_CALLBACK(al_on_drag_reject), NULL);
    g_signal_connect(gShell.webview, "drag-drop", G_CALLBACK(al_on_drag_reject), NULL);

    gShell.window = gtk_window_new(GTK_WINDOW_TOPLEVEL);
    gtk_window_set_title(GTK_WINDOW(gShell.window), gShell.title);
    gtk_window_set_default_size(GTK_WINDOW(gShell.window), 1180, 780);
    GdkGeometry geo = {.min_width = 820, .min_height = 560};
    gtk_window_set_geometry_hints(GTK_WINDOW(gShell.window), NULL, &geo, GDK_HINT_MIN_SIZE);
    gtk_window_set_position(GTK_WINDOW(gShell.window), GTK_WIN_POS_CENTER);
    g_signal_connect(gShell.window, "destroy", G_CALLBACK(al_on_window_destroy), NULL);
    gtk_container_add(GTK_CONTAINER(gShell.window), gShell.webview);
    gtk_widget_show_all(gShell.webview);
    gtk_drag_dest_unset(gShell.webview);
    if (!gShell.hidden_window) {
        gtk_widget_show(gShell.window);
    }

    // Load only after the network block list is installed (fail closed if it cannot be).
    al_install_network_block_then_load();
}

void al_run_app(const char *title, const char *initial_url, int dev_mode, int dev_port, int hidden_window) {
    if (!gtk_init_check(NULL, NULL)) {
        fprintf(stderr, "Verity cannot start: no display is available.\n");
        exit(1);
    }
    memset(&gShell, 0, sizeof(gShell));
    gShell.title = al_dup_or_default(title, "Verity");
    gShell.initial_url = al_dup_or_default(initial_url, "accesslayer://app/index.html");
    gShell.dev_mode = dev_mode != 0;
    gShell.dev_port = dev_port;
    gShell.hidden_window = hidden_window != 0;
    gShell.next_reply_id = 1;
    gDialogs = g_hash_table_new_full(g_int64_hash, g_int64_equal, g_free, NULL);
    g_set_prgname("accesslayer");
    g_set_application_name("Verity");

    al_build_window();
    gtk_main();
    al_notify_terminate_once();
}

static gboolean al_stop_idle(gpointer p) {
    (void)p;
    gtk_main_quit();
    return G_SOURCE_REMOVE;
}

void al_stop_app(void) {
    g_idle_add(al_stop_idle, NULL);
}

// ---------------------------------------------------------------------------------------
// Native dialogs (outside the WebView; Cancel is the default response)

typedef struct {
    guint64 req_id;
    char *title, *message, *detail, *confirm_label, *cancel_label, *alternative_label, *placeholder;
    gboolean destructive;
    gboolean is_secret;
    // sensitive marks a dialog whose detail is a secret, such as a recovery phrase.
    gboolean sensitive;
    GtkWidget *entry;
} ALDialogJob;

// al_wipe_free zeroes a NUL-terminated glib string before freeing it.
static void al_wipe_free(char *p) {
    if (p) {
        explicit_bzero(p, strlen(p));
        g_free(p);
    }
}

void al_free_cstring_wiped(char *p) {
    if (p) {
        explicit_bzero(p, strlen(p));
        free(p);
    }
}

static void al_free_dialog_job(ALDialogJob *j) {
    // Every string is wiped: the detail of a Sensitive dialog is a secret (VHA-021).
    al_wipe_free(j->title); al_wipe_free(j->message); al_wipe_free(j->detail);
    al_wipe_free(j->confirm_label); al_wipe_free(j->cancel_label); al_wipe_free(j->alternative_label);
    al_wipe_free(j->placeholder);
    explicit_bzero(j, sizeof(*j));
    g_free(j);
}

static void al_forget_dialog(guint64 id) {
    g_hash_table_remove(gDialogs, &id);
}

static void al_on_dialog_response(GtkDialog *dialog, gint response, gpointer data) {
    ALDialogJob *j = data;
    if (j->is_secret) {
        if (response == GTK_RESPONSE_ACCEPT) {
            const char *text = gtk_entry_get_text(GTK_ENTRY(j->entry));
            size_t n = text ? strlen(text) : 0;
            char *copy = g_malloc0(n + 1);
            if (n) {
                memcpy(copy, text, n);
            }
            alGoSecretDone(j->req_id, 1, copy, n);
            explicit_bzero(copy, n + 1);
            g_free(copy);
        } else {
            alGoSecretDone(j->req_id, 0, "", 0);
        }
        gtk_entry_set_text(GTK_ENTRY(j->entry), "");
    } else {
        int choice = response == GTK_RESPONSE_ACCEPT ? 1 : 0;
        if (j->alternative_label && response == GTK_RESPONSE_APPLY) {
            choice = 2;
        }
        if (j->sensitive) {
            // Release GTK's copy of the secret as soon as the dialog answers.
            g_object_set(dialog, "secondary-text", "", NULL);
        }
        alGoConfirmDone(j->req_id, choice);
    }
    al_forget_dialog(j->req_id);
    gtk_widget_destroy(GTK_WIDGET(dialog));
    al_free_dialog_job(j);
}

static gboolean al_dialog_idle(gpointer p) {
    ALDialogJob *j = p;
    GtkWindow *parent = (gShell.window && !gShell.hidden_window) ? GTK_WINDOW(gShell.window) : NULL;
    GtkWidget *dialog = gtk_message_dialog_new(
        parent, GTK_DIALOG_MODAL | GTK_DIALOG_DESTROY_WITH_PARENT,
        j->destructive ? GTK_MESSAGE_WARNING : GTK_MESSAGE_QUESTION, GTK_BUTTONS_NONE,
        "%s", j->title);
    if (j->detail && j->detail[0]) {
        char *text = g_strdup_printf("%s\n\n%s", j->message, j->detail);
        gtk_message_dialog_format_secondary_text(GTK_MESSAGE_DIALOG(dialog), "%s", text);
        al_wipe_free(text);
        if (j->sensitive) {
            // No X11 or Wayland API keeps one window out of a screen capture; at least keep
            // the secret's dialog out of the task bar and window switchers.
            gtk_window_set_skip_taskbar_hint(GTK_WINDOW(dialog), TRUE);
            gtk_window_set_skip_pager_hint(GTK_WINDOW(dialog), TRUE);
        }
    } else {
        gtk_message_dialog_format_secondary_text(GTK_MESSAGE_DIALOG(dialog), "%s", j->message);
    }
    // Cancel is added first and is the default, so Return and Space both decline.
    gtk_dialog_add_button(GTK_DIALOG(dialog), j->cancel_label, GTK_RESPONSE_CANCEL);
    GtkWidget *confirm = gtk_dialog_add_button(GTK_DIALOG(dialog), j->confirm_label, GTK_RESPONSE_ACCEPT);
    if (j->alternative_label) {
        gtk_dialog_add_button(GTK_DIALOG(dialog), j->alternative_label, GTK_RESPONSE_APPLY);
    }
    if (j->destructive) {
        gtk_style_context_add_class(gtk_widget_get_style_context(confirm), "destructive-action");
    }
    if (j->is_secret) {
        GtkWidget *entry = gtk_entry_new();
        gtk_entry_set_visibility(GTK_ENTRY(entry), FALSE);
        gtk_entry_set_input_purpose(GTK_ENTRY(entry), GTK_INPUT_PURPOSE_PASSWORD);
        gtk_entry_set_placeholder_text(GTK_ENTRY(entry), j->placeholder);
        gtk_entry_set_activates_default(GTK_ENTRY(entry), TRUE);
        gtk_widget_set_size_request(entry, 360, -1);
        gtk_box_pack_start(GTK_BOX(gtk_dialog_get_content_area(GTK_DIALOG(dialog))), entry, FALSE, FALSE, 6);
        gtk_widget_show(entry);
        gtk_dialog_set_default_response(GTK_DIALOG(dialog), GTK_RESPONSE_ACCEPT);
        gtk_widget_grab_focus(entry);
        j->entry = entry;
    } else {
        gtk_dialog_set_default_response(GTK_DIALOG(dialog), GTK_RESPONSE_CANCEL);
        gtk_widget_grab_focus(gtk_dialog_get_widget_for_response(GTK_DIALOG(dialog), GTK_RESPONSE_CANCEL));
    }
    guint64 *key = g_new(guint64, 1);
    *key = j->req_id;
    g_hash_table_insert(gDialogs, key, dialog);
    g_signal_connect(dialog, "response", G_CALLBACK(al_on_dialog_response), j);
    gtk_window_present(GTK_WINDOW(dialog));
    return G_SOURCE_REMOVE;
}

void al_confirm_dialog(
    uint64_t req_id, const char *title, const char *message, const char *detail,
    const char *confirm_label, const char *cancel_label, const char *alternative_label, int destructive,
    int sensitive
) {
    ALDialogJob *j = g_new0(ALDialogJob, 1);
    j->req_id = req_id;
    j->title = al_dup_or_default(title, "Confirm");
    j->message = al_dup_or_default(message, "");
    j->detail = al_dup_or_default(detail, NULL);
    j->confirm_label = al_dup_or_default(confirm_label, "Confirm");
    j->cancel_label = al_dup_or_default(cancel_label, "Cancel");
    if (alternative_label && alternative_label[0]) {
        j->alternative_label = g_strdup(alternative_label);
    }
    j->destructive = destructive != 0;
    j->sensitive = sensitive != 0;
    g_idle_add(al_dialog_idle, j);
}

void al_secret_dialog(
    uint64_t req_id, const char *title, const char *message, const char *placeholder,
    const char *confirm_label, const char *cancel_label
) {
    ALDialogJob *j = g_new0(ALDialogJob, 1);
    j->req_id = req_id;
    j->title = al_dup_or_default(title, "Enter Secret");
    j->message = al_dup_or_default(message, "");
    j->placeholder = al_dup_or_default(placeholder, "");
    j->confirm_label = al_dup_or_default(confirm_label, "Save");
    j->cancel_label = al_dup_or_default(cancel_label, "Cancel");
    j->is_secret = TRUE;
    g_idle_add(al_dialog_idle, j);
}

static gboolean al_dismiss_idle(gpointer p) {
    guint64 id = GPOINTER_TO_SIZE(p);
    GtkWidget *dialog = g_hash_table_lookup(gDialogs, &id);
    if (dialog) {
        // Triggers al_on_dialog_response, which reports a decline and frees the job.
        gtk_dialog_response(GTK_DIALOG(dialog), GTK_RESPONSE_DELETE_EVENT);
    }
    return G_SOURCE_REMOVE;
}

void al_dismiss_dialog(uint64_t req_id) {
    g_idle_add(al_dismiss_idle, GSIZE_TO_POINTER((gsize)req_id));
}

typedef struct { char *title, *message; } ALFatalJob;

static gboolean al_fatal_idle(gpointer p) {
    ALFatalJob *j = p;
    if (gShell.webview) {
        gtk_widget_destroy(gShell.webview);
        gShell.webview = NULL;
    }
    GtkWidget *dialog = gtk_message_dialog_new(NULL, GTK_DIALOG_MODAL, GTK_MESSAGE_ERROR,
                                               GTK_BUTTONS_NONE, "%s", j->title);
    gtk_message_dialog_format_secondary_text(GTK_MESSAGE_DIALOG(dialog), "%s", j->message);
    gtk_dialog_add_button(GTK_DIALOG(dialog), "Quit", GTK_RESPONSE_CLOSE);
    gtk_dialog_run(GTK_DIALOG(dialog));
    gtk_widget_destroy(dialog);
    gtk_main_quit();
    g_free(j->title);
    g_free(j->message);
    g_free(j);
    return G_SOURCE_REMOVE;
}

void al_fatal_alert(const char *title, const char *message) {
    ALFatalJob *j = g_new0(ALFatalJob, 1);
    j->title = al_dup_or_default(title, "Verity cannot start");
    j->message = al_dup_or_default(message, "");
    g_idle_add(al_fatal_idle, j);
}

// ---------------------------------------------------------------------------------------
// Data directory and browsers

int al_data_dir(char **out_path, char **out_err) {
    const char *base = g_get_user_data_dir();
    if (!base || base[0] == '\0') {
        al_set_err(out_err, "user data directory unavailable");
        return 0;
    }
    char *full = g_build_filename(base, "AccessLayer", NULL);
    if (out_path) {
        *out_path = strdup(full);
    }
    g_free(full);
    return 1;
}

// Installed web browsers: handlers of https that also open text/html, which excludes apps
// that register https only for sign-in callbacks.
static GList *al_installed_browsers(void) {
    GList *https = g_app_info_get_all_for_type("x-scheme-handler/https");
    GList *html = g_app_info_get_all_for_type("text/html");
    GList *out = NULL;
    for (GList *l = https; l; l = l->next) {
        GAppInfo *a = l->data;
        const char *id = g_app_info_get_id(a);
        if (!id || !g_app_info_should_show(a)) {
            continue;
        }
        for (GList *h = html; h; h = h->next) {
            if (g_strcmp0(id, g_app_info_get_id(h->data)) == 0) {
                out = g_list_prepend(out, g_object_ref(a));
                break;
            }
        }
    }
    g_list_free_full(https, g_object_unref);
    g_list_free_full(html, g_object_unref);
    return out;
}

static gint al_browser_sort(gconstpointer a, gconstpointer b, gpointer def_id) {
    gboolean da = g_strcmp0(g_app_info_get_id((GAppInfo *)a), def_id) == 0;
    gboolean db = g_strcmp0(g_app_info_get_id((GAppInfo *)b), def_id) == 0;
    if (da != db) {
        return da ? -1 : 1;
    }
    int c = g_utf8_collate(g_app_info_get_display_name((GAppInfo *)a), g_app_info_get_display_name((GAppInfo *)b));
    return c ? c : g_strcmp0(g_app_info_get_id((GAppInfo *)a), g_app_info_get_id((GAppInfo *)b));
}

static void al_json_string(GString *out, const char *s) {
    g_string_append_c(out, '"');
    for (; *s; s++) {
        unsigned char c = (unsigned char)*s;
        switch (c) {
        case '"': g_string_append(out, "\\\""); break;
        case '\\': g_string_append(out, "\\\\"); break;
        case '\n': g_string_append(out, "\\n"); break;
        case '\r': g_string_append(out, "\\r"); break;
        case '\t': g_string_append(out, "\\t"); break;
        default:
            if (c < 0x20) {
                g_string_append_printf(out, "\\u%04x", c);
            } else {
                g_string_append_c(out, (char)c);
            }
        }
    }
    g_string_append_c(out, '"');
}

int al_list_browsers(char **out_json, size_t *out_len, char **out_err) {
    GAppInfo *def = g_app_info_get_default_for_uri_scheme("https");
    char *def_id = def && g_app_info_get_id(def) ? g_strdup(g_app_info_get_id(def)) : NULL;
    if (def) {
        g_object_unref(def);
    }
    GList *browsers = g_list_sort_with_data(al_installed_browsers(), al_browser_sort, def_id);
    GString *js = g_string_new("[");
    gboolean first = TRUE;
    for (GList *l = browsers; l; l = l->next) {
        GAppInfo *a = l->data;
        if (!first) {
            g_string_append_c(js, ',');
        }
        first = FALSE;
        g_string_append(js, "{\"bundleId\":");
        al_json_string(js, g_app_info_get_id(a));
        g_string_append(js, ",\"displayName\":");
        al_json_string(js, g_app_info_get_display_name(a));
        g_string_append_printf(js, ",\"isDefault\":%s}",
                               g_strcmp0(g_app_info_get_id(a), def_id) == 0 ? "true" : "false");
    }
    g_string_append_c(js, ']');
    g_list_free_full(browsers, g_object_unref);
    g_free(def_id);
    if (!out_json || !out_len) {
        g_string_free(js, TRUE);
        al_set_err(out_err, "failed to serialize browser list");
        return 0;
    }
    *out_len = js->len;
    *out_json = strdup(js->str);
    g_string_free(js, TRUE);
    return *out_json != NULL;
}

int al_open_external_url(const char *url_str, char **out_err) {
    if (!url_str || url_str[0] == '\0') {
        al_set_err(out_err, "empty url");
        return 0;
    }
    if (strlen(url_str) > AL_MAX_URL_BYTES) {
        al_set_err(out_err, "url exceeds maximum length");
        return 0;
    }
    if (!g_utf8_validate(url_str, -1, NULL) || al_contains_control_chars(url_str)) {
        al_set_err(out_err, "invalid url encoding or control characters");
        return 0;
    }
    GUri *u = g_uri_parse(url_str, G_URI_FLAGS_NONE, NULL);
    gboolean ok = u && g_strcmp0(g_uri_get_scheme(u), "https") == 0 &&
                  g_uri_get_host(u) && g_uri_get_host(u)[0] != '\0' &&
                  g_uri_get_user(u) == NULL && g_uri_get_password(u) == NULL;
    if (u) {
        g_uri_unref(u);
    }
    if (!ok) {
        al_set_err(out_err, "only valid https URLs without userinfo are permitted");
        return 0;
    }
    GError *err = NULL;
    if (!g_app_info_launch_default_for_uri(url_str, NULL, &err)) {
        al_set_err(out_err, err ? err->message : "failed to open URL");
        g_clear_error(&err);
        return 0;
    }
    return 1;
}

int al_open_bridge_url(const char *bundle_id, const char *bridge_url, int activate, char **out_err) {
    (void)activate;
    if (g_main_context_is_owner(g_main_context_default())) {
        al_set_err(out_err, "bridge browser launch must not run on main thread");
        return 0;
    }
    if (!bundle_id || !bridge_url || bundle_id[0] == '\0' || bridge_url[0] == '\0') {
        al_set_err(out_err, "missing bundle id or bridge url");
        return 0;
    }
    if (strlen(bridge_url) > AL_MAX_URL_BYTES) {
        al_set_err(out_err, "bridge url exceeds maximum length");
        return 0;
    }
    if (!g_utf8_validate(bridge_url, -1, NULL) || al_contains_control_chars(bridge_url) ||
        !g_utf8_validate(bundle_id, -1, NULL)) {
        al_set_err(out_err, "invalid bundle id or bridge url");
        return 0;
    }
    GUri *u = g_uri_parse(bridge_url, G_URI_FLAGS_NONE, NULL);
    gboolean ok = u && g_strcmp0(g_uri_get_scheme(u), "http") == 0 &&
                  g_strcmp0(g_uri_get_host(u), "127.0.0.1") == 0 &&
                  g_uri_get_port(u) == AL_BRIDGE_PORT &&
                  g_uri_get_user(u) == NULL && g_uri_get_password(u) == NULL;
    if (u) {
        g_uri_unref(u);
    }
    if (!ok) {
        al_set_err(out_err, "bridge url outside fixed loopback origin");
        return 0;
    }

    // Resolve the id strictly against installed web browsers so arbitrary apps cannot be launched.
    GList *browsers = al_installed_browsers();
    GAppInfo *chosen = NULL;
    for (GList *l = browsers; l; l = l->next) {
        if (g_strcmp0(g_app_info_get_id(l->data), bundle_id) == 0) {
            chosen = g_object_ref(l->data);
            break;
        }
    }
    g_list_free_full(browsers, g_object_unref);
    if (!chosen) {
        al_set_err(out_err, "selected browser is not an installed web browser");
        return 0;
    }
    GList *uris = g_list_append(NULL, (gpointer)bridge_url);
    GError *err = NULL;
    gboolean launched = g_app_info_launch_uris(chosen, uris, NULL, &err);
    g_list_free(uris);
    g_object_unref(chosen);
    if (!launched) {
        al_set_err(out_err, err ? err->message : "failed to launch browser");
        g_clear_error(&err);
        return 0;
    }
    return 1;
}

typedef struct {
    guint64 req_id;
    gsize max_bytes;
} ALPickJob;

static void al_on_pick_response(GtkNativeDialog *dialog, gint response, gpointer data) {
    ALPickJob *j = data;
    if (response != GTK_RESPONSE_ACCEPT) {
        alGoPickDone(j->req_id, 0, NULL, NULL, 0);
    } else {
        GFile *file = gtk_file_chooser_get_file(GTK_FILE_CHOOSER(dialog));
        GFileInfo *info = file ? g_file_query_info(file, G_FILE_ATTRIBUTE_STANDARD_SIZE, G_FILE_QUERY_INFO_NONE, NULL, NULL) : NULL;
        gchar *contents = NULL;
        gsize len = 0;
        if (!info || (gsize)g_file_info_get_size(info) > j->max_bytes) {
            alGoPickDone(j->req_id, -1, NULL, NULL, 0);
        } else if (g_file_load_contents(file, NULL, &contents, &len, NULL, NULL) && len <= j->max_bytes) {
            gchar *name = g_file_get_basename(file);
            alGoPickDone(j->req_id, 1, name, (void *)contents, len);
            g_free(name);
        } else {
            alGoPickDone(j->req_id, -1, NULL, NULL, 0);
        }
        g_free(contents);
        if (info) {
            g_object_unref(info);
        }
        if (file) {
            g_object_unref(file);
        }
    }
    g_object_unref(dialog);
    g_free(j);
}

static gboolean al_pick_idle(gpointer data) {
    ALPickJob *j = data;
    GtkFileChooserNative *dialog = gtk_file_chooser_native_new(
        "Attach a PDF, image, or text file", GTK_WINDOW(gShell.window), GTK_FILE_CHOOSER_ACTION_OPEN, "_Attach", "_Cancel");
    GtkFileFilter *filter = gtk_file_filter_new();
    gtk_file_filter_set_name(filter, "PDF, images, and text");
    const char *types[] = {"application/pdf", "image/png", "image/jpeg", "text/plain", "text/markdown"};
    for (size_t i = 0; i < sizeof(types) / sizeof(types[0]); i++) {
        gtk_file_filter_add_mime_type(filter, types[i]);
    }
    gtk_file_filter_add_pattern(filter, "*.txt");
    gtk_file_filter_add_pattern(filter, "*.md");
    gtk_file_chooser_add_filter(GTK_FILE_CHOOSER(dialog), filter);
    gtk_native_dialog_set_modal(GTK_NATIVE_DIALOG(dialog), TRUE);
    g_signal_connect(dialog, "response", G_CALLBACK(al_on_pick_response), j);
    gtk_native_dialog_show(GTK_NATIVE_DIALOG(dialog));
    return G_SOURCE_REMOVE;
}

void al_pick_document(uint64_t req_id, size_t max_bytes) {
    ALPickJob *j = g_new0(ALPickJob, 1);
    j->req_id = req_id;
    j->max_bytes = max_bytes;
    g_idle_add(al_pick_idle, j);
}

typedef struct {
    guint64 req_id;
    gchar *name;
    gchar *text;
    GtkFileChooserNative *dialog;
} ALSaveReceiptJob;

static ALSaveReceiptJob *gSaveReceipt = NULL;

static void al_on_save_receipt(GtkNativeDialog *dialog, gint response, gpointer data) {
    ALSaveReceiptJob *j = data;
    int status = 0;
    if (response == GTK_RESPONSE_ACCEPT) {
        GFile *file = gtk_file_chooser_get_file(GTK_FILE_CHOOSER(dialog));
        gchar *path = file && g_file_is_native(file) ? g_file_get_path(file) : NULL;
        status = path && al_write_receipt_pdf(j->text, path) ? 1 : -1;
        g_free(path);
        if (file) g_object_unref(file);
    }
    if (gSaveReceipt == j) gSaveReceipt = NULL;
    alGoSaveDone(j->req_id, status);
    gtk_native_dialog_hide(dialog);
    g_object_unref(dialog);
    g_free(j->name);
    g_free(j->text);
    g_free(j);
}

static gboolean al_save_receipt_idle(gpointer data) {
    ALSaveReceiptJob *j = data;
    j->dialog = gtk_file_chooser_native_new("Download receipt", GTK_WINDOW(gShell.window),
        GTK_FILE_CHOOSER_ACTION_SAVE, "_Save", "_Cancel");
    gtk_file_chooser_set_current_name(GTK_FILE_CHOOSER(j->dialog), j->name);
    gtk_file_chooser_set_local_only(GTK_FILE_CHOOSER(j->dialog), TRUE);
    gtk_file_chooser_set_do_overwrite_confirmation(GTK_FILE_CHOOSER(j->dialog), TRUE);
    GtkFileFilter *filter = gtk_file_filter_new();
    gtk_file_filter_set_name(filter, "PDF receipt");
    gtk_file_filter_add_mime_type(filter, "application/pdf");
    gtk_file_chooser_add_filter(GTK_FILE_CHOOSER(j->dialog), filter);
    gtk_native_dialog_set_modal(GTK_NATIVE_DIALOG(j->dialog), TRUE);
    g_signal_connect(j->dialog, "response", G_CALLBACK(al_on_save_receipt), j);
    gSaveReceipt = j;
    gtk_native_dialog_show(GTK_NATIVE_DIALOG(j->dialog));
    return G_SOURCE_REMOVE;
}

void al_save_receipt(uint64_t req_id, const char *name, const char *text) {
    ALSaveReceiptJob *j = g_new0(ALSaveReceiptJob, 1);
    j->req_id = req_id;
    j->name = g_strdup(name);
    j->text = g_strdup(text);
    g_idle_add(al_save_receipt_idle, j);
}

static gboolean al_cancel_save_receipt_idle(gpointer data) {
    guint64 *id = data;
    if (gSaveReceipt && gSaveReceipt->req_id == *id)
        al_on_save_receipt(GTK_NATIVE_DIALOG(gSaveReceipt->dialog), GTK_RESPONSE_CANCEL, gSaveReceipt);
    g_free(id);
    return G_SOURCE_REMOVE;
}

void al_cancel_save_receipt(uint64_t req_id) {
    guint64 *id = g_new(guint64, 1);
    *id = req_id;
    g_idle_add(al_cancel_save_receipt_idle, id);
}

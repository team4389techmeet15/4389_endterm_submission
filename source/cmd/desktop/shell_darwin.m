// memset_s (C11 Annex K) wipes secrets in a way the compiler may not remove.
#define __STDC_WANT_LIB_EXT1__ 1
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#import <UniformTypeIdentifiers/UniformTypeIdentifiers.h>
#include <stdlib.h>
#include <string.h>

#import "shell_darwin.h"
#include "_cgo_export.h"

static const NSUInteger kALMaxIPCRequestBytes = 256 * 1024;
static const NSUInteger kALMaxURLBytes = 2048;
// script-src 'none': the page itself runs no script. The bundle is injected natively into an
// isolated content world (see kALAppWorldName), which page-world script cannot reach.
static NSString *const kALStrictCSP =
    @"default-src 'none'; "
    @"script-src 'none'; "
    @"style-src 'self'; "
    @"img-src 'self'; "
    @"font-src 'self'; "
    @"connect-src 'none'; "
    @"frame-src 'none'; "
    @"object-src 'none'; "
    @"base-uri 'none'; "
    @"form-action 'none'; "
    @"require-trusted-types-for 'script'; "
    @"trusted-types 'none'";

static char *al_dup_nsstring(NSString *s) {
    if (!s) {
        return NULL;
    }
    NS_VALID_UNTIL_END_OF_SCOPE NSString *pinned = s;
    const char *utf8 = [pinned UTF8String];
    if (!utf8) {
        return NULL;
    }
    return strdup(utf8);
}

static NSString *al_nsstring_or_default(const char *raw, NSString *fallback) {
    if (!raw || raw[0] == '\0') {
        return fallback;
    }
    NSString *converted = [NSString stringWithUTF8String:raw];
    return (converted.length > 0) ? converted : fallback;
}

static BOOL al_contains_control_chars(NSString *s) {
    NSUInteger len = s.length;
    for (NSUInteger i = 0; i < len; i++) {
        unichar ch = [s characterAtIndex:i];
        if (ch < 0x20 || ch == 0x7F) {
            return YES;
        }
    }
    return NO;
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

static BOOL al_is_allowed_edit_menu_item(NSMenuItem *item) {
    if (!item || item.isSeparatorItem || item.hasSubmenu) {
        return NO;
    }
    SEL action = item.action;
    if (action == @selector(copy:) ||
        action == @selector(paste:) ||
        action == @selector(cut:) ||
        action == @selector(selectAll:) ||
        action == @selector(delete:) ||
        action == @selector(undo:) ||
        action == @selector(redo:)) {
        return YES;
    }
    NSString *ident = item.identifier;
    if (ident.length > 0) {
        if ([ident isEqualToString:@"WKMenuItemIdentifierCopy"] ||
            [ident isEqualToString:@"WKMenuItemIdentifierCut"] ||
            [ident isEqualToString:@"WKMenuItemIdentifierPaste"] ||
            [ident isEqualToString:@"WKMenuItemIdentifierSelectAll"]) {
            return YES;
        }
    }
    return NO;
}

static void al_filter_context_menu(NSMenu *menu) {
    if (!menu) {
        return;
    }
    NSArray<NSMenuItem *> *items = [menu.itemArray copy];
    for (NSMenuItem *item in items) {
        if (!al_is_allowed_edit_menu_item(item)) {
            [menu removeItem:item];
        }
    }
}

@interface ALLockedWebView : WKWebView
@end

@implementation ALLockedWebView

- (instancetype)initWithFrame:(CGRect)frame configuration:(WKWebViewConfiguration *)configuration {
    self = [super initWithFrame:frame configuration:configuration];
    if (self) {
        [super unregisterDraggedTypes];
    }
    return self;
}

- (void)registerForDraggedTypes:(NSArray<NSPasteboardType> *)newTypes {
    (void)newTypes;
    // Intentionally ignore drag registration so WebKit cannot re-enable drop targets post-init.
}

- (NSDragOperation)draggingEntered:(id<NSDraggingInfo>)sender {
    (void)sender;
    return NSDragOperationNone;
}

- (NSDragOperation)draggingUpdated:(id<NSDraggingInfo>)sender {
    (void)sender;
    return NSDragOperationNone;
}

- (void)draggingExited:(id<NSDraggingInfo>)sender {
    (void)sender;
}

- (BOOL)prepareForDragOperation:(id<NSDraggingInfo>)sender {
    (void)sender;
    return NO;
}

- (BOOL)performDragOperation:(id<NSDraggingInfo>)sender {
    (void)sender;
    return NO;
}

- (void)concludeDragOperation:(id<NSDraggingInfo>)sender {
    (void)sender;
}

- (BOOL)wantsPeriodicDraggingUpdates {
    return NO;
}

- (void)willOpenMenu:(NSMenu *)menu withEvent:(NSEvent *)event {
    [super willOpenMenu:menu withEvent:event];
    al_filter_context_menu(menu);
}

@end

@interface ALShellController : NSObject <
    NSApplicationDelegate,
    NSWindowDelegate,
    WKURLSchemeHandler,
    WKScriptMessageHandlerWithReply,
    WKNavigationDelegate,
    WKUIDelegate
>
@property (nonatomic, copy) NSString *windowTitle;
@property (nonatomic, copy) NSString *initialURLString;
@property (nonatomic, assign) BOOL devMode;
@property (nonatomic, assign) int devPort;
@property (nonatomic, assign) BOOL hiddenWindow;
@property (nonatomic, strong) NSWindow *window;
@property (nonatomic, strong) ALLockedWebView *webView;
@property (nonatomic, strong) NSMutableDictionary<NSNumber *, void (^)(id _Nullable, NSString * _Nullable)> *pendingReplies;
@property (nonatomic, strong) NSMutableSet<NSValue *> *activeTasks;
@property (nonatomic, assign) uint64_t nextReplyID;
@property (nonatomic, assign) BOOL initialLoadFinished;
@property (nonatomic, assign) NSUInteger loadGen;
@property (nonatomic, strong) NSArray<NSDate *> *restartTimes;
#ifdef AL_GATE
@property (nonatomic, assign) ALSecurityStats stats;
#endif
@end

static ALShellController *gShellController = nil;

// The app bundle and the api message handler live in this named content world. Page-world
// script (anything injected into the document) cannot see window.webkit.messageHandlers.api
// or the app's globals, and the page CSP forbids page script entirely.
static NSString *const kALAppWorldName = @"accesslayer-app";
static WKContentWorld *gAppWorld = nil;

// WebKit does not apply the page's Trusted Types policy inside an isolated world, so the app
// world locks the raw HTML sinks itself before the bundle runs.
static NSString *const kALSinkLockScript =
    @"(() => {"
    @"  const deny = (name) => function () { throw new TypeError(name + ' is disabled in Access Layer'); };"
    @"  const lockSetter = (proto, prop) => {"
    @"    const d = proto && Object.getOwnPropertyDescriptor(proto, prop);"
    @"    if (d && d.configurable) Object.defineProperty(proto, prop, { get: d.get, set: deny(prop), configurable: false });"
    @"  };"
    @"  const lockValue = (obj, prop, value) => {"
    @"    if (obj && prop in obj) Object.defineProperty(obj, prop, { value, writable: false, configurable: false });"
    @"  };"
    @"  const lockMethod = (obj, prop) => lockValue(obj, prop, deny(prop));"
    // Raw HTML parsing sinks (Element.prototype.innerHTML is locked last so kALSinkProbeScript proves the full lock ran).
    @"  lockSetter(Element.prototype, 'outerHTML');"
    @"  lockSetter(ShadowRoot.prototype, 'innerHTML');"
    @"  lockSetter(HTMLIFrameElement.prototype, 'srcdoc');"
    @"  lockMethod(Element.prototype, 'insertAdjacentHTML');"
    @"  lockMethod(Element.prototype, 'setHTMLUnsafe');"
    @"  lockMethod(ShadowRoot.prototype, 'setHTMLUnsafe');"
    @"  lockMethod(Document, 'parseHTMLUnsafe');"
    @"  lockMethod(Document.prototype, 'write');"
    @"  lockMethod(Document.prototype, 'writeln');"
    @"  lockMethod(Document.prototype, 'execCommand');"
    @"  lockMethod(Range.prototype, 'createContextualFragment');"
    @"  lockMethod(DOMParser.prototype, 'parseFromString');"
    // Attributes that run code or load HTML. Preact attaches event handlers with addEventListener.
    @"  const unsafeAttr = (name) => { const n = String(name).toLowerCase(); return n.startsWith('on') || n === 'srcdoc'; };"
    @"  const setAttr = Element.prototype.setAttribute;"
    @"  const setAttrNS = Element.prototype.setAttributeNS;"
    @"  lockValue(Element.prototype, 'setAttribute', function (name, value) {"
    @"    if (unsafeAttr(name)) throw new TypeError('setAttribute(' + name + ') is disabled in Access Layer');"
    @"    return setAttr.call(this, name, value);"
    @"  });"
    @"  lockValue(Element.prototype, 'setAttributeNS', function (ns, name, value) {"
    @"    if (unsafeAttr(String(name).split(':').pop())) throw new TypeError('setAttributeNS(' + name + ') is disabled in Access Layer');"
    @"    return setAttrNS.call(this, ns, name, value);"
    @"  });"
    // Frames: an about:blank child frame never navigates, so WebKit never injects this lock into
    // it and its fresh prototypes would be unlocked. The app needs no frames or plugins.
    @"  const frameTags = new Set(['iframe', 'frame', 'object', 'embed']);"
    @"  const createEl = Document.prototype.createElement;"
    @"  const createElNS = Document.prototype.createElementNS;"
    @"  lockValue(Document.prototype, 'createElement', function (tag, opts) {"
    @"    if (frameTags.has(String(tag).toLowerCase())) throw new TypeError('<' + tag + '> is disabled in Access Layer');"
    @"    return createEl.call(this, tag, opts);"
    @"  });"
    @"  lockValue(Document.prototype, 'createElementNS', function (ns, tag, opts) {"
    @"    if (frameTags.has(String(tag).split(':').pop().toLowerCase())) throw new TypeError('<' + tag + '> is disabled in Access Layer');"
    @"    return createElNS.call(this, ns, tag, opts);"
    @"  });"
    // String-to-code. eval and every function constructor reachable from a function value.
    @"  lockValue(window, 'eval', deny('eval'));"
    @"  const ctors = [function () {}, async function () {}, function* () {}, async function* () {}].map((f) => f.constructor);"
    @"  for (const C of ctors) {"
    @"    const blocked = deny(C.name || 'Function');"
    @"    lockValue(C.prototype, 'constructor', blocked);"
    @"  }"
    @"  lockValue(window, 'Function', deny('Function'));"
    @"  for (const t of ['setTimeout', 'setInterval']) {"
    @"    const orig = window[t];"
    @"    lockValue(window, t, function (handler, ...rest) {"
    @"      if (typeof handler !== 'function') throw new TypeError(t + ' with a string is disabled in Access Layer');"
    @"      return orig.call(window, handler, ...rest);"
    @"    });"
    @"  }"
    @"  lockSetter(Element.prototype, 'innerHTML');"
    @"})();";

// WebRTC's ICE/STUN traffic is UDP that neither the CSP nor the content rule list sees, so
// both worlds lose the WebRTC constructors. Page script cannot run under script-src 'none';
// the page-world copy is defense in depth. engine_darwin.m installs it on the Railgun engine
// page too, which holds viewing and spending keys.
NSString *const kALWebRTCLockScript =
    @"(() => {"
    @"  for (const name of ['RTCPeerConnection', 'webkitRTCPeerConnection', 'RTCSessionDescription', 'RTCIceCandidate', 'RTCDataChannel']) {"
    @"    if (name in window) Object.defineProperty(window, name, { value: function () { throw new TypeError(name + ' is disabled in Access Layer'); }, writable: false, configurable: false });"
    @"  }"
    @"})();";

// Probe run in both worlds after load: true only if a raw HTML sink throws TypeError.
static NSString *const kALSinkProbeScript =
    @"try { document.createElement('div').innerHTML = '<b></b>'; return false; } catch (e) { return e instanceof TypeError; }";

static WKContentWorld *al_app_world(ALShellController *ctrl) {
    if (ctrl.devMode || gAppWorld == nil) {
        return [WKContentWorld pageWorld];
    }
    return gAppWorld;
}

@implementation ALShellController

- (instancetype)init {
    self = [super init];
    if (self) {
        _pendingReplies = [NSMutableDictionary dictionary];
        _activeTasks = [NSMutableSet set];
        _nextReplyID = 1;
#ifdef AL_GATE
        memset(&_stats, 0, sizeof(_stats));
#endif
    }
    return self;
}

- (void)buildMainMenu {
    NSMenu *mainMenu = [[NSMenu alloc] initWithTitle:@"MainMenu"];

    // Application menu.
    NSMenuItem *appMenuItem = [[NSMenuItem alloc] initWithTitle:@"Verity" action:nil keyEquivalent:@""];
    NSMenu *appMenu = [[NSMenu alloc] initWithTitle:@"Verity"];
    [appMenu addItemWithTitle:@"About Verity" action:@selector(orderFrontStandardAboutPanel:) keyEquivalent:@""];
    [appMenu addItem:[NSMenuItem separatorItem]];
    [appMenu addItemWithTitle:@"Hide Verity" action:@selector(hide:) keyEquivalent:@"h"];
    NSMenuItem *hideOthers = [appMenu addItemWithTitle:@"Hide Others" action:@selector(hideOtherApplications:) keyEquivalent:@"h"];
    hideOthers.keyEquivalentModifierMask = NSEventModifierFlagOption | NSEventModifierFlagCommand;
    [appMenu addItemWithTitle:@"Show All" action:@selector(unhideAllApplications:) keyEquivalent:@""];
    [appMenu addItem:[NSMenuItem separatorItem]];
    [appMenu addItemWithTitle:@"Quit Verity" action:@selector(terminate:) keyEquivalent:@"q"];
    appMenuItem.submenu = appMenu;
    [mainMenu addItem:appMenuItem];

    // Edit menu with nil-target standard responder actions so Cmd+C/V/X/A/Z work inside WKWebView.
    NSMenuItem *editMenuItem = [[NSMenuItem alloc] initWithTitle:@"Edit" action:nil keyEquivalent:@""];
    NSMenu *editMenu = [[NSMenu alloc] initWithTitle:@"Edit"];
    [editMenu addItemWithTitle:@"Undo" action:@selector(undo:) keyEquivalent:@"z"];
    NSMenuItem *redoItem = [editMenu addItemWithTitle:@"Redo" action:@selector(redo:) keyEquivalent:@"Z"];
    redoItem.keyEquivalentModifierMask = NSEventModifierFlagShift | NSEventModifierFlagCommand;
    [editMenu addItem:[NSMenuItem separatorItem]];
    [editMenu addItemWithTitle:@"Cut" action:@selector(cut:) keyEquivalent:@"x"];
    [editMenu addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@"c"];
    [editMenu addItemWithTitle:@"Paste" action:@selector(paste:) keyEquivalent:@"v"];
    [editMenu addItemWithTitle:@"Select All" action:@selector(selectAll:) keyEquivalent:@"a"];
    editMenuItem.submenu = editMenu;
    [mainMenu addItem:editMenuItem];

    // Window menu.
    NSMenuItem *windowMenuItem = [[NSMenuItem alloc] initWithTitle:@"Window" action:nil keyEquivalent:@""];
    NSMenu *windowMenu = [[NSMenu alloc] initWithTitle:@"Window"];
    [windowMenu addItemWithTitle:@"Minimize" action:@selector(performMiniaturize:) keyEquivalent:@"m"];
    [windowMenu addItemWithTitle:@"Close" action:@selector(performClose:) keyEquivalent:@"w"];
    windowMenuItem.submenu = windowMenu;
    [mainMenu addItem:windowMenuItem];

    [NSApp setMainMenu:mainMenu];
    [NSApp setWindowsMenu:windowMenu];
}

- (void)applicationDidFinishLaunching:(NSNotification *)notification {
    (void)notification;
    [self buildMainMenu];

    WKWebViewConfiguration *config = [[WKWebViewConfiguration alloc] init];
    config.websiteDataStore = [WKWebsiteDataStore nonPersistentDataStore];
    config.preferences.javaScriptCanOpenWindowsAutomatically = NO;
    config.preferences.fraudulentWebsiteWarningEnabled = NO;
    config.defaultWebpagePreferences.allowsContentJavaScript = YES;
    [config setURLSchemeHandler:self forURLScheme:@"accesslayer"];

    WKUserContentController *ucc = [[WKUserContentController alloc] init];
    if (self.devMode) {
        // Vite dev server: scripts load into the page world with hot reload.
        [ucc addScriptMessageHandlerWithReply:self contentWorld:[WKContentWorld pageWorld] name:@"api"];
    } else {
        gAppWorld = [WKContentWorld worldWithName:kALAppWorldName];
        char *jsPtr = NULL;
        size_t jsLen = 0;
        char *mimePtr = NULL;
        int jsStatus = 0;
        alGoServeAsset("/app.js", &jsPtr, &jsLen, &mimePtr, &jsStatus);
        NSString *bundle = (jsStatus == 200 && jsPtr && jsLen > 0)
            ? [[NSString alloc] initWithBytes:jsPtr length:jsLen encoding:NSUTF8StringEncoding]
            : nil;
        if (jsPtr) {
            free(jsPtr);
        }
        if (mimePtr) {
            free(mimePtr);
        }
        [ucc addUserScript:[[WKUserScript alloc] initWithSource:kALSinkLockScript
                                                  injectionTime:WKUserScriptInjectionTimeAtDocumentStart
                                               forMainFrameOnly:NO
                                                 inContentWorld:gAppWorld]];
        if (!bundle) {
            alGoBundleUnavailable();
            return;
        }
        [ucc addUserScript:[[WKUserScript alloc] initWithSource:bundle
                                                  injectionTime:WKUserScriptInjectionTimeAtDocumentEnd
                                               forMainFrameOnly:YES
                                                 inContentWorld:gAppWorld]];
        [ucc addScriptMessageHandlerWithReply:self contentWorld:gAppWorld name:@"api"];
    }
    for (WKContentWorld *world in self.devMode ? @[[WKContentWorld pageWorld]] : @[[WKContentWorld pageWorld], gAppWorld]) {
        [ucc addUserScript:[[WKUserScript alloc] initWithSource:kALWebRTCLockScript
                                                  injectionTime:WKUserScriptInjectionTimeAtDocumentStart
                                               forMainFrameOnly:NO
                                                 inContentWorld:world]];
    }
    config.userContentController = ucc;

    NSRect frame = NSMakeRect(0, 0, 1180, 780);
    NSWindowStyleMask style = NSWindowStyleMaskTitled |
                              NSWindowStyleMaskClosable |
                              NSWindowStyleMaskMiniaturizable |
                              NSWindowStyleMaskResizable;
    self.window = [[NSWindow alloc] initWithContentRect:frame
                                              styleMask:style
                                                backing:NSBackingStoreBuffered
                                                  defer:NO];
    self.window.title = self.windowTitle ?: @"Verity";
    self.window.minSize = NSMakeSize(820, 560);
    self.window.delegate = self;
    [self.window center];

    self.webView = [[ALLockedWebView alloc] initWithFrame:self.window.contentView.bounds configuration:config];
    self.webView.autoresizingMask = NSViewWidthSizable | NSViewHeightSizable;
    self.webView.navigationDelegate = self;
    self.webView.UIDelegate = self;
    self.webView.allowsLinkPreview = NO;
    self.webView.allowsBackForwardNavigationGestures = NO;
    if (@available(macOS 13.3, *)) {
        self.webView.inspectable = self.devMode ? YES : NO;
#ifdef AL_GATE
        _stats.inspectable = self.webView.inspectable ? 1 : 0;
#endif
    }
#ifdef AL_GATE
    _stats.persistent_store = self.webView.configuration.websiteDataStore.persistent ? 1 : 0;
    _stats.dragged_types_count = (int)self.webView.registeredDraggedTypes.count;
#endif

    [self.window.contentView addSubview:self.webView];
    if (!self.hiddenWindow) {
        [self.window makeKeyAndOrderFront:nil];
        [NSApp activateIgnoringOtherApps:YES];
    } else {
        [self.window orderOut:nil];
    }

    // Load only after the network block list is installed (fail closed if it cannot be).
    [self installNetworkBlockListThen:^{
        NSURL *startURL = [NSURL URLWithString:self.initialURLString ?: @"accesslayer://app/index.html"];
        NSURLRequest *req = [NSURLRequest requestWithURL:startURL
                                             cachePolicy:NSURLRequestReloadIgnoringLocalCacheData
                                         timeoutInterval:15.0];
        [self.webView loadRequest:req];
    }];
}

// al_network_rules returns the content rule list JSON: block everything except the app's own
// scheme, plus the Vite dev server origin when devPort > 0.
static NSString *al_network_rules(int devPort) {
    NSMutableString *rules = [NSMutableString stringWithString:
        @"[{\"trigger\":{\"url-filter\":\".*\"},\"action\":{\"type\":\"block\"}},"
        @"{\"trigger\":{\"url-filter\":\"^accesslayer://app/\"},\"action\":{\"type\":\"ignore-previous-rules\"}}"];
    if (devPort > 0) {
        // Content-blocker regexes do not support disjunctions, so one rule per scheme.
        for (NSString *scheme in @[@"http", @"ws"]) {
            [rules appendFormat:
                @",{\"trigger\":{\"url-filter\":\"^%@://127\\\\.0\\\\.0\\\\.1:%d/\"},\"action\":{\"type\":\"ignore-previous-rules\"}}",
                scheme, devPort];
        }
    }
    [rules appendString:@"]"];
    return rules;
}

// WebKit skips the page CSP (connect-src 'none' and friends) for script running in an
// isolated content world; the gate saw fetch, XHR, WebSocket and sendBeacon reach a server
// from the app world. A content rule list applies to every world, so it blocks every load
// that is not the app's own scheme. All model and RPC traffic goes through Go egress instead.
- (void)installNetworkBlockListThen:(void (^)(void))next {
    NSString *rules = al_network_rules(self.devMode ? self.devPort : 0);
    [[WKContentRuleListStore defaultStore]
        compileContentRuleListForIdentifier:@"accesslayer-network-block"
                     encodedContentRuleList:rules
                          completionHandler:^(WKContentRuleList *list, NSError *error) {
        dispatch_async(dispatch_get_main_queue(), ^{
            if (!list || error) {
                alGoNetworkBlockListFailed();
                return;
            }
            [self.webView.configuration.userContentController addContentRuleList:list];
#ifdef AL_GATE
            self->_stats.network_block_list = 1;
#endif
            next();
        });
    }];
}

- (BOOL)applicationShouldTerminateAfterLastWindowClosed:(NSApplication *)sender {
    (void)sender;
    return !self.hiddenWindow;
}

- (void)applicationWillTerminate:(NSNotification *)notification {
    (void)notification;
    alGoOnAppWillTerminate();
}

#pragma mark - WKURLSchemeHandler

- (void)webView:(WKWebView *)webView startURLSchemeTask:(id<WKURLSchemeTask>)urlSchemeTask {
    (void)webView;
    NSValue *taskKey = [NSValue valueWithNonretainedObject:urlSchemeTask];
    [self.activeTasks addObject:taskKey];

    NSURL *url = urlSchemeTask.request.URL;
    if (!url ||
        ![url.scheme isEqualToString:@"accesslayer"] ||
        ![url.host isEqualToString:@"app"] ||
        (url.port != nil && url.port.integerValue != 0) ||
        url.user != nil ||
        url.password != nil) {
        if ([self.activeTasks containsObject:taskKey]) {
            [self.activeTasks removeObject:taskKey];
            [urlSchemeTask didFailWithError:[NSError errorWithDomain:NSURLErrorDomain
                                                                code:NSURLErrorUnsupportedURL
                                                            userInfo:nil]];
        }
        return;
    }

    NSString *method = urlSchemeTask.request.HTTPMethod ?: @"GET";
    if (![method isEqualToString:@"GET"]) {
        NSDictionary<NSString *, NSString *> *headers = @{
            @"Content-Type": @"text/plain; charset=utf-8",
            @"X-Content-Type-Options": @"nosniff",
            @"Cache-Control": @"no-store",
            @"Referrer-Policy": @"no-referrer",
            @"Content-Security-Policy": kALStrictCSP,
        };
        NSHTTPURLResponse *resp = [[NSHTTPURLResponse alloc] initWithURL:url
                                                              statusCode:405
                                                             HTTPVersion:@"HTTP/1.1"
                                                            headerFields:headers];
        if ([self.activeTasks containsObject:taskKey]) {
            [urlSchemeTask didReceiveResponse:resp];
        }
        if ([self.activeTasks containsObject:taskKey]) {
            [self.activeTasks removeObject:taskKey];
            [urlSchemeTask didFinish];
        }
        return;
    }

    NS_VALID_UNTIL_END_OF_SCOPE NSString *pathStr = url.path.length > 0 ? url.path : @"/index.html";
    // Reject embedded NUL characters (e.g. percent-decoded %00) before passing to C string API.
    if ([pathStr rangeOfString:@"\0" options:NSLiteralSearch].location != NSNotFound) {
        if ([self.activeTasks containsObject:taskKey]) {
            [self.activeTasks removeObject:taskKey];
            [urlSchemeTask didFailWithError:[NSError errorWithDomain:NSURLErrorDomain
                                                                code:NSURLErrorBadURL
                                                            userInfo:nil]];
        }
        return;
    }

    const char *cPath = [pathStr UTF8String];
    if (!cPath) {
        if ([self.activeTasks containsObject:taskKey]) {
            [self.activeTasks removeObject:taskKey];
            [urlSchemeTask didFailWithError:[NSError errorWithDomain:NSURLErrorDomain
                                                                code:NSURLErrorBadURL
                                                            userInfo:nil]];
        }
        return;
    }

    char *bodyPtr = NULL;
    size_t bodyLen = 0;
    char *mimePtr = NULL;
    int statusCode = 404;

    alGoServeAsset((char *)cPath, &bodyPtr, &bodyLen, &mimePtr, &statusCode);

    NSString *mime = (mimePtr ? [NSString stringWithUTF8String:mimePtr] : nil) ?: @"text/plain; charset=utf-8";
    NSData *bodyData = (bodyPtr && bodyLen > 0) ? [NSData dataWithBytes:bodyPtr length:bodyLen] : [NSData data];
    if (bodyPtr) {
        free(bodyPtr);
    }
    if (mimePtr) {
        free(mimePtr);
    }

    if (![self.activeTasks containsObject:taskKey]) {
        return;
    }

    NSDictionary<NSString *, NSString *> *headers = @{
        @"Content-Type": mime,
        @"Content-Length": [NSString stringWithFormat:@"%lu", (unsigned long)bodyData.length],
        @"X-Content-Type-Options": @"nosniff",
        @"Cache-Control": @"no-store",
        @"Referrer-Policy": @"no-referrer",
        @"Access-Control-Allow-Origin": @"accesslayer://app",
        @"Content-Security-Policy": kALStrictCSP,
    };
    NSHTTPURLResponse *resp = [[NSHTTPURLResponse alloc] initWithURL:url
                                                          statusCode:statusCode
                                                         HTTPVersion:@"HTTP/1.1"
                                                        headerFields:headers];
    [urlSchemeTask didReceiveResponse:resp];
    if (![self.activeTasks containsObject:taskKey]) {
        return;
    }
    if (bodyData.length > 0) {
        [urlSchemeTask didReceiveData:bodyData];
    }
    if ([self.activeTasks containsObject:taskKey]) {
        [self.activeTasks removeObject:taskKey];
        [urlSchemeTask didFinish];
    }
}

- (void)webView:(WKWebView *)webView stopURLSchemeTask:(id<WKURLSchemeTask>)urlSchemeTask {
    (void)webView;
    NSValue *taskKey = [NSValue valueWithNonretainedObject:urlSchemeTask];
    [self.activeTasks removeObject:taskKey];
}

#pragma mark - WKScriptMessageHandlerWithReply

- (void)userContentController:(WKUserContentController *)userContentController
      didReceiveScriptMessage:(WKScriptMessage *)message
                 replyHandler:(void (^)(id _Nullable reply, NSString * _Nullable errorMessage))replyHandler {
    (void)userContentController;
    WKFrameInfo *frameInfo = message.frameInfo;
    WKSecurityOrigin *origin = frameInfo.securityOrigin;
    NS_VALID_UNTIL_END_OF_SCOPE NSString *protoStr = origin.protocol ?: @"";
    NS_VALID_UNTIL_END_OF_SCOPE NSString *hostStr = origin.host ?: @"";
    const char *proto = [protoStr UTF8String] ?: "";
    const char *host = [hostStr UTF8String] ?: "";
    int allowed = al_validate_script_origin(
        frameInfo.isMainFrame ? 1 : 0,
        proto,
        host,
        (long)origin.port,
        self.devMode ? 1 : 0,
        self.devPort
    );
    if (!allowed) {
#ifdef AL_GATE
        _stats.ipc_rejected++;
#endif
        replyHandler(nil, @"forbidden origin or frame");
        return;
    }

    if (![message.body isKindOfClass:[NSString class]]) {
        replyHandler(nil, @"IPC payload must be a JSON string");
        return;
    }
    NS_VALID_UNTIL_END_OF_SCOPE NSData *payloadData = [(NSString *)message.body dataUsingEncoding:NSUTF8StringEncoding];
    if (!payloadData || payloadData.length == 0 || payloadData.length > kALMaxIPCRequestBytes) {
        replyHandler(nil, @"IPC payload size out of bounds");
        return;
    }

    uint64_t replyID = self.nextReplyID++;
    self.pendingReplies[@(replyID)] = [replyHandler copy];
    alGoDispatchIPC(replyID, (char *)payloadData.bytes, payloadData.length);
}

#pragma mark - WKNavigationDelegate

- (BOOL)isAllowedInitialURL:(NSURL *)url {
    if (!url) {
        return NO;
    }
    if ([url.scheme isEqualToString:@"accesslayer"] &&
        [url.host isEqualToString:@"app"] &&
        (url.port == nil || url.port.integerValue == 0) &&
        url.user == nil &&
        url.password == nil &&
        url.query == nil &&
        ([url.path isEqualToString:@"/index.html"] || [url.path isEqualToString:@"/"] || url.path.length == 0)) {
        return YES;
    }
    if (self.devMode &&
        self.devPort > 0 &&
        [url.scheme isEqualToString:@"http"] &&
        [url.host isEqualToString:@"127.0.0.1"] &&
        url.port != nil &&
        url.port.intValue == self.devPort &&
        url.user == nil &&
        url.password == nil) {
        return YES;
    }
    return NO;
}

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationAction:(WKNavigationAction *)navigationAction
                    decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
    (void)webView;
    BOOL isMain = navigationAction.targetFrame != nil && navigationAction.targetFrame.isMainFrame;
    BOOL isAllowedURL = [self isAllowedInitialURL:navigationAction.request.URL];
    if (isMain && isAllowedURL) {
        if (!self.devMode) {
            if (!self.initialLoadFinished && navigationAction.navigationType == WKNavigationTypeOther) {
                decisionHandler(WKNavigationActionPolicyAllow);
                return;
            }
        } else {
            if (navigationAction.navigationType == WKNavigationTypeOther ||
                navigationAction.navigationType == WKNavigationTypeReload) {
                decisionHandler(WKNavigationActionPolicyAllow);
                return;
            }
        }
    }
#ifdef AL_GATE
    _stats.nav_cancelled++;
#endif
    decisionHandler(WKNavigationActionPolicyCancel);
}

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationResponse:(WKNavigationResponse *)navigationResponse
                      decisionHandler:(void (^)(WKNavigationResponsePolicy))decisionHandler {
    (void)webView;
    BOOL allowLoad = (!self.devMode && !self.initialLoadFinished) || self.devMode;
    if (navigationResponse.isForMainFrame && allowLoad &&
        [self isAllowedInitialURL:navigationResponse.response.URL]) {
        decisionHandler(WKNavigationResponsePolicyAllow);
        return;
    }
#ifdef AL_GATE
    _stats.nav_cancelled++;
#endif
    decisionHandler(WKNavigationResponsePolicyCancel);
}

- (void)webView:(WKWebView *)webView didFinishNavigation:(WKNavigation *)navigation {
    (void)navigation;
    self.initialLoadFinished = YES;
    self.loadGen++;
    if (!self.devMode) {
        [self probeSinks:webView attempt:0 gen:self.loadGen];
    }
#ifdef AL_GATE
    _stats.page_loaded = 1;
    alGoOnPageLoaded();
#endif
}

// probeSinks checks the sink lock once per load and reports to Go. Older system WebKit ignores
// require-trusted-types-for, which would silently drop the runtime raw-HTML ban, so the page
// world must enforce Trusted Types and the app world must have its sink lock. A probe that
// errors is retried once; a second error fails closed (0, which quits) unless a WebContent
// crash advanced loadGen or reset initialLoadFinished, because the reloaded page probes again.
- (void)probeSinks:(WKWebView *)webView attempt:(int)attempt gen:(NSUInteger)gen {
    WKContentWorld *appWorld = al_app_world(self);
    void (^failed)(void) = ^{
        if (!self.initialLoadFinished || self.loadGen != gen) {
            return; // A crash reload is under way or already replaced this load.
        }
        if (attempt == 0) {
            dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(0.5 * NSEC_PER_SEC)), dispatch_get_main_queue(), ^{
                if (self.initialLoadFinished && self.loadGen == gen) {
                    [self probeSinks:webView attempt:1 gen:gen];
                }
            });
            return;
        }
        // A crash during this probe may fail it before webViewWebContentProcessDidTerminate:
        // runs, so wait one main-queue turn and check again before failing closed.
        dispatch_async(dispatch_get_main_queue(), ^{
            if (self.initialLoadFinished && self.loadGen == gen) {
                alGoTrustedTypesResult(0);
            }
        });
    };
    [webView callAsyncJavaScript:kALSinkProbeScript
                       arguments:@{}
                         inFrame:nil
                  inContentWorld:[WKContentWorld pageWorld]
               completionHandler:^(id _Nullable pageResult, NSError * _Nullable pageError) {
        if (pageError != nil) {
            failed();
            return;
        }
        BOOL pageOK = [pageResult isKindOfClass:[NSNumber class]] && [(NSNumber *)pageResult boolValue];
        [webView callAsyncJavaScript:kALSinkProbeScript
                           arguments:@{}
                             inFrame:nil
                      inContentWorld:appWorld
                   completionHandler:^(id _Nullable appResult, NSError * _Nullable appError) {
            if (appError != nil) {
                failed();
                return;
            }
            if (!self.initialLoadFinished || self.loadGen != gen) {
                return;
            }
            BOOL appOK = [appResult isKindOfClass:[NSNumber class]] && [(NSNumber *)appResult boolValue];
            // 1: both hold. 2: app world locked, page-world Trusted Types missing (older
            // WebKit; the page runs no script under script-src 'none'). 0: app world unlocked.
            alGoTrustedTypesResult(appOK ? (pageOK ? 1 : 2) : 0);
        }];
    }];
}

- (void)webViewWebContentProcessDidTerminate:(WKWebView *)webView {
    // A crashed or jetsammed WebContent process leaves a blank window. Fail every pending IPC
    // reply, reopen the initial-load gate, and reload the fixed start URL natively.
    NSDictionary *pending = [self.pendingReplies copy];
    [self.pendingReplies removeAllObjects];
    for (NSNumber *key in pending) {
        void (^handler)(id _Nullable, NSString * _Nullable) = pending[key];
        handler(nil, @"web content process restarted");
    }
    self.initialLoadFinished = NO;
    self.loadGen++;
    // A bundle that crashes WebContent on every load must not reload forever.
    NSDate *now = [NSDate date];
    NSMutableArray<NSDate *> *recent = [NSMutableArray array];
    for (NSDate *d in self.restartTimes ?: @[]) {
        if ([now timeIntervalSinceDate:d] < 60.0) {
            [recent addObject:d];
        }
    }
    [recent addObject:now];
    self.restartTimes = recent;
    if (recent.count > 3) {
        alGoWebContentCrashLoop();
        return;
    }
    alGoOnWebContentRestart();
    NSURL *startURL = [NSURL URLWithString:self.initialURLString ?: @"accesslayer://app/index.html"];
    [webView loadRequest:[NSURLRequest requestWithURL:startURL
                                          cachePolicy:NSURLRequestReloadIgnoringLocalCacheData
                                      timeoutInterval:15.0]];
}

#pragma mark - WKUIDelegate

- (nullable WKWebView *)webView:(WKWebView *)webView
 createWebViewWithConfiguration:(WKWebViewConfiguration *)configuration
            forNavigationAction:(WKNavigationAction *)navigationAction
                 windowFeatures:(WKWindowFeatures *)windowFeatures {
    (void)webView;
    (void)configuration;
    (void)navigationAction;
    (void)windowFeatures;
#ifdef AL_GATE
    _stats.popup_blocked++;
#endif
    return nil;
}

- (void)webView:(WKWebView *)webView
    runOpenPanelWithParameters:(WKOpenPanelParameters *)parameters
              initiatedByFrame:(WKFrameInfo *)frame
             completionHandler:(void (^)(NSArray<NSURL *> * _Nullable URLs))completionHandler {
    (void)webView;
    (void)parameters;
    (void)frame;
#ifdef AL_GATE
    _stats.file_panel_blocked++;
#endif
    completionHandler(nil);
}

- (void)webView:(WKWebView *)webView
    requestMediaCapturePermissionForOrigin:(WKSecurityOrigin *)origin
                          initiatedByFrame:(WKFrameInfo *)frame
                                      type:(WKMediaCaptureType)type
                           decisionHandler:(void (^)(WKPermissionDecision decision))decisionHandler {
    (void)webView;
    (void)origin;
    (void)frame;
    (void)type;
#ifdef AL_GATE
    _stats.media_denied++;
#endif
    decisionHandler(WKPermissionDecisionDeny);
}

- (void)webView:(WKWebView *)webView
    runJavaScriptAlertPanelWithMessage:(NSString *)message
                      initiatedByFrame:(WKFrameInfo *)frame
                     completionHandler:(void (^)(void))completionHandler {
    (void)webView;
    (void)message;
    (void)frame;
#ifdef AL_GATE
    _stats.alert_suppressed++;
#endif
    completionHandler();
}

- (void)webView:(WKWebView *)webView
    runJavaScriptConfirmPanelWithMessage:(NSString *)message
                        initiatedByFrame:(WKFrameInfo *)frame
                       completionHandler:(void (^)(BOOL result))completionHandler {
    (void)webView;
    (void)message;
    (void)frame;
#ifdef AL_GATE
    _stats.confirm_suppressed++;
#endif
    completionHandler(NO);
}

- (void)webView:(WKWebView *)webView
    runJavaScriptTextInputPanelWithPrompt:(NSString *)prompt
                              defaultText:(nullable NSString *)defaultText
                         initiatedByFrame:(WKFrameInfo *)frame
                        completionHandler:(void (^)(NSString * _Nullable result))completionHandler {
    (void)webView;
    (void)prompt;
    (void)defaultText;
    (void)frame;
#ifdef AL_GATE
    _stats.prompt_suppressed++;
#endif
    completionHandler(nil);
}

@end

#pragma mark - C Bridge Functions

void al_run_app(const char *title, const char *initial_url, int dev_mode, int dev_port, int hidden_window) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        [NSApp setActivationPolicy:hidden_window ? NSApplicationActivationPolicyAccessory : NSApplicationActivationPolicyRegular];

        ALShellController *ctrl = [[ALShellController alloc] init];
        ctrl.windowTitle = al_nsstring_or_default(title, @"Verity");
        ctrl.initialURLString = al_nsstring_or_default(initial_url, @"accesslayer://app/index.html");
        ctrl.devMode = dev_mode != 0;
        ctrl.devPort = dev_port;
        ctrl.hiddenWindow = hidden_window != 0;

        gShellController = ctrl;
        [NSApp setDelegate:ctrl];
        [NSApp run];
    }
}

void al_stop_app(void) {
    @autoreleasepool {
        dispatch_async(dispatch_get_main_queue(), ^{
            [NSApp stop:nil];
            NSEvent *evt = [NSEvent otherEventWithType:NSEventTypeApplicationDefined
                                              location:NSZeroPoint
                                         modifierFlags:0
                                             timestamp:0
                                          windowNumber:0
                                               context:nil
                                               subtype:0
                                                 data1:0
                                                 data2:0];
            if (evt) {
                [NSApp postEvent:evt atStart:YES];
            }
        });
    }
}

void al_shell_focus_window(void) {
    @autoreleasepool {
        dispatch_async(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            if (!ctrl || !ctrl.window || ctrl.hiddenWindow) {
                return;
            }
            if (ctrl.window.isMiniaturized) {
                [ctrl.window deminiaturize:nil];
            }
            [NSApp activateIgnoringOtherApps:YES];
            [ctrl.window makeKeyAndOrderFront:nil];
        });
    }
}

void al_ipc_reply(uint64_t reply_id, const char *json_bytes, size_t len) {
    @autoreleasepool {
        NSString *reply = [[NSString alloc] initWithBytes:json_bytes length:len encoding:NSUTF8StringEncoding];
        dispatch_async(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            if (!ctrl) {
                return;
            }
            NSNumber *key = @(reply_id);
            void (^handler)(id _Nullable, NSString * _Nullable) = ctrl.pendingReplies[key];
            [ctrl.pendingReplies removeObjectForKey:key];
            if (handler) {
                handler(reply ?: @"{\"ok\":false,\"error\":{\"code\":\"internal_error\",\"message\":\"invalid utf8\"}}", nil);
            }
        });
    }
}

void al_push_notice(const char *json_bytes, size_t len) {
    @autoreleasepool {
        if (!json_bytes || len == 0) {
            return;
        }
        NSData *data = [NSData dataWithBytes:json_bytes length:len];
        dispatch_async(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            if (!ctrl || !ctrl.webView) {
                return;
            }
            NSError *err = nil;
            id obj = [NSJSONSerialization JSONObjectWithData:data options:0 error:&err];
            if (err || !obj) {
                return;
            }
            NSString *script = @"if (typeof window.__alReceiveNotice === 'function') { window.__alReceiveNotice(notice); } else { (window.__alPendingNotices = window.__alPendingNotices || []).push(notice); }";
            [ctrl.webView callAsyncJavaScript:script
                                    arguments:@{@"notice": obj}
                                      inFrame:nil
                               inContentWorld:al_app_world(ctrl)
                            completionHandler:nil];
        });
    }
}

// Native dialogs currently shown, keyed by Go request ID. Main thread only.
static NSMutableDictionary<NSNumber *, NSAlert *> *gDialogs = nil;

// Presents alert as a sheet on the main window (or app-modal when no window is visible) and
// calls done exactly once with the response. Go serializes dialogs, so at most one is shown.
static void al_present_alert(uint64_t req_id, NSAlert *alert, void (^done)(NSModalResponse)) {
    if (!gDialogs) {
        gDialogs = [NSMutableDictionary dictionary];
    }
    gDialogs[@(req_id)] = alert;
    void (^finish)(NSModalResponse) = ^(NSModalResponse resp) {
        [gDialogs removeObjectForKey:@(req_id)];
        done(resp);
    };
    ALShellController *ctrl = gShellController;
    [NSApp activateIgnoringOtherApps:YES];
    if (ctrl.window && !ctrl.hiddenWindow) {
        // Always a sheet: an app-modal runModal inside this main-queue block would keep
        // al_dismiss_dialog (and IPC replies) from running until the user answered.
        if (ctrl.window.isMiniaturized) {
            [ctrl.window deminiaturize:nil];
        }
        [ctrl.window makeKeyAndOrderFront:nil];
        [alert beginSheetModalForWindow:ctrl.window completionHandler:finish];
    } else {
        finish([alert runModal]);
    }
}

void al_pick_document(uint64_t req_id, size_t max_bytes) {
    dispatch_async(dispatch_get_main_queue(), ^{
        NSOpenPanel *panel = [NSOpenPanel openPanel];
        panel.canChooseFiles = YES;
        panel.canChooseDirectories = NO;
        panel.allowsMultipleSelection = NO;
        panel.resolvesAliases = YES;
        panel.message = @"Choose a PDF, image, or text file to read on this device.";
        panel.prompt = @"Attach";
        NSMutableArray<UTType *> *allowed = [NSMutableArray arrayWithArray:@[
            UTTypePDF, UTTypePNG, UTTypeJPEG, UTTypeHEIC, UTTypePlainText
        ]];
        UTType *mdType = [UTType typeWithFilenameExtension:@"md"];
        if (mdType) {
            [allowed addObject:mdType];
        }
        panel.allowedContentTypes = allowed;
        void (^finish)(NSModalResponse) = ^(NSModalResponse resp) {
            NSURL *url = panel.URLs.firstObject;
            if (resp != NSModalResponseOK || !url) {
                alGoPickDone(req_id, 0, NULL, NULL, 0);
                return;
            }
            // The sandbox grants read access to the chosen file (files.user-selected.read-only).
            NSNumber *size = nil;
            [url getResourceValue:&size forKey:NSURLFileSizeKey error:nil];
            if (size == nil || size.unsignedLongLongValue > max_bytes) {
                alGoPickDone(req_id, -1, NULL, NULL, 0);
                return;
            }
            NSData *data = [NSData dataWithContentsOfURL:url options:NSDataReadingUncached error:nil];
            if (!data || data.length > max_bytes) {
                alGoPickDone(req_id, -1, NULL, NULL, 0);
                return;
            }
            NSString *name = url.lastPathComponent;
            // Transcode HEIC photos to PNG natively so the portable WASM OCR reader can read them.
            UTType *contentType = nil;
            [url getResourceValue:&contentType forKey:NSURLContentTypeKey error:nil];
            if (contentType && [contentType conformsToType:UTTypeHEIC]) {
                NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:data];
                NSData *png = rep ? [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}] : nil;
                if (!png || png.length == 0 || png.length > max_bytes) {
                    alGoPickDone(req_id, -1, NULL, NULL, 0);
                    return;
                }
                data = png;
                name = [[name stringByDeletingPathExtension] stringByAppendingPathExtension:@"png"];
            }
            alGoPickDone(req_id, 1, (char *)name.UTF8String, (void *)data.bytes, data.length);
        };
        ALShellController *ctrl = gShellController;
        [NSApp activateIgnoringOtherApps:YES];
        if (ctrl.window && !ctrl.hiddenWindow) {
            [ctrl.window makeKeyAndOrderFront:nil];
            [panel beginSheetModalForWindow:ctrl.window completionHandler:finish];
        } else {
            finish([panel runModal]);
        }
    });
}

void al_dismiss_dialog(uint64_t req_id) {
    dispatch_async(dispatch_get_main_queue(), ^{
        NSAlert *alert = gDialogs[@(req_id)];
        if (!alert) {
            return;
        }
        NSWindow *parent = alert.window.sheetParent;
        if (parent) {
            [parent endSheet:alert.window returnCode:NSModalResponseAbort];
        } else {
            [NSApp abortModal];
        }
    });
}

void al_free_cstring_wiped(char *p) {
    if (!p) {
        return;
    }
    size_t n = strlen(p) + 1;
    memset_s(p, n, 0, n);
    free(p);
}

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
) {
    @autoreleasepool {
        NSString *nsTitle = al_nsstring_or_default(title, @"Confirm");
        NSString *nsMsg = al_nsstring_or_default(message, @"");
        __block NSString *nsDetail = al_nsstring_or_default(detail, nil);
        NSString *nsConfirm = al_nsstring_or_default(confirm_label, @"Confirm");
        NSString *nsCancel = al_nsstring_or_default(cancel_label, @"Cancel");
        NSString *nsAlternative = al_nsstring_or_default(alternative_label, nil);

        dispatch_async(dispatch_get_main_queue(), ^{
            NSAlert *alert = [[NSAlert alloc] init];
            if (sensitive) {
                // A Sensitive dialog shows a secret such as a recovery phrase (VHA-021): keep
                // its window out of screenshots, screen recording and screen sharing.
                alert.window.sharingType = NSWindowSharingNone;
            }
            alert.alertStyle = destructive ? NSAlertStyleCritical : NSAlertStyleInformational;
            alert.messageText = nsTitle;
            if (nsDetail.length > 0) {
                alert.informativeText = [NSString stringWithFormat:@"%@\n\n%@", nsMsg, nsDetail];
            } else {
                alert.informativeText = nsMsg;
            }
            // Cancel is added first so it is the default Return-key button (DA-04 / DA-06).
            NSButton *cancelBtn = [alert addButtonWithTitle:nsCancel];
            NSButton *confirmBtn = [alert addButtonWithTitle:nsConfirm];
            cancelBtn.keyEquivalent = @"\r";
            confirmBtn.keyEquivalent = @"";
            if (nsAlternative.length > 0) {
                NSButton *alternativeBtn = [alert addButtonWithTitle:nsAlternative];
                alternativeBtn.keyEquivalent = @"";
            }
            // Keyboard focus starts on Cancel too, so Space and Return both decline.
            [alert layout];
            alert.window.initialFirstResponder = cancelBtn;

            al_present_alert(req_id, alert, ^(NSModalResponse resp) {
                int choice = resp == NSAlertSecondButtonReturn ? 1 : 0;
                if (nsAlternative.length > 0 && resp == NSAlertThirdButtonReturn) {
                    choice = 2;
                }
                if (sensitive) {
                    // Drop the alert's and this block's references to the secret as soon as
                    // the dialog closes, so the strings are released now and not with the
                    // alert. Foundation strings cannot be wiped in place.
                    alert.informativeText = @"";
                    nsDetail = nil;
                }
                alGoConfirmDone(req_id, choice);
            });
        });
    }
}

void al_secret_dialog(
    uint64_t req_id,
    const char *title,
    const char *message,
    const char *placeholder,
    const char *confirm_label,
    const char *cancel_label
) {
    @autoreleasepool {
        NSString *nsTitle = al_nsstring_or_default(title, @"Enter Secret");
        NSString *nsMsg = al_nsstring_or_default(message, @"");
        NSString *nsPlaceholder = al_nsstring_or_default(placeholder, @"");
        NSString *nsConfirm = al_nsstring_or_default(confirm_label, @"Save");
        NSString *nsCancel = al_nsstring_or_default(cancel_label, @"Cancel");

        dispatch_async(dispatch_get_main_queue(), ^{
            NSAlert *alert = [[NSAlert alloc] init];
            alert.alertStyle = NSAlertStyleInformational;
            alert.messageText = nsTitle;
            alert.informativeText = nsMsg;

            NSSecureTextField *field = [[NSSecureTextField alloc] initWithFrame:NSMakeRect(0, 0, 360, 24)];
            field.placeholderString = nsPlaceholder;
            alert.accessoryView = field;

            [alert addButtonWithTitle:nsConfirm];
            NSButton *cancelBtn = [alert addButtonWithTitle:nsCancel];
            cancelBtn.keyEquivalent = @"\033";

            [alert layout];
            [alert.window setInitialFirstResponder:field];

            al_present_alert(req_id, alert, ^(NSModalResponse resp) {
                if (resp == NSAlertFirstButtonReturn) {
                    NSString *val = field.stringValue ?: @"";
                    NSUInteger maxLen = [val maximumLengthOfBytesUsingEncoding:NSUTF8StringEncoding] + 1;
                    char *buf = (char *)calloc(1, maxLen);
                    if (!buf) {
                        [alert.window endEditingFor:field];
                        field.stringValue = @"";
                        alGoSecretDone(req_id, 0, "", 0);
                        return;
                    }
                    size_t actualLen = 0;
                    if ([val getCString:buf maxLength:maxLen encoding:NSUTF8StringEncoding]) {
                        actualLen = strlen(buf);
                    }
                    [alert.window endEditingFor:field];
                    field.stringValue = @"";
                    alGoSecretDone(req_id, 1, buf, actualLen);
                    memset_s(buf, maxLen, 0, maxLen);
                    free(buf);
                } else {
                    [alert.window endEditingFor:field];
                    field.stringValue = @"";
                    alGoSecretDone(req_id, 0, "", 0);
                }
            });
        });
    }
}

void al_fatal_alert(const char *title, const char *message) {
    @autoreleasepool {
        NSString *nsTitle = al_nsstring_or_default(title, @"Verity cannot start");
        NSString *nsMsg = al_nsstring_or_default(message, @"");
        dispatch_async(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            [ctrl.webView removeFromSuperview];
            ctrl.webView = nil;
            NSAlert *alert = [[NSAlert alloc] init];
            alert.alertStyle = NSAlertStyleCritical;
            alert.messageText = nsTitle;
            alert.informativeText = nsMsg;
            [alert addButtonWithTitle:@"Quit"];
            [NSApp activateIgnoringOtherApps:YES];
            [alert runModal];
            [NSApp terminate:nil];
        });
    }
}

int al_data_dir(char **out_path, char **out_err) {
    @autoreleasepool {
        NSArray<NSString *> *dirs = NSSearchPathForDirectoriesInDomains(
            NSApplicationSupportDirectory,
            NSUserDomainMask,
            YES
        );
        if (dirs.count == 0) {
            if (out_err) {
                *out_err = strdup("application support directory unavailable");
            }
            return 0;
        }
        NSString *full = [dirs[0] stringByAppendingPathComponent:@"AccessLayer"];
        char *dup = al_dup_nsstring(full);
        if (!dup) {
            if (out_err) {
                *out_err = strdup("failed to encode data directory path");
            }
            return 0;
        }
        if (out_path) {
            *out_path = dup;
        } else {
            free(dup);
        }
        return 1;
    }
}

// True when the bundle declares that it opens HTML documents. Many apps register http(s) URL
// schemes for sign-in callbacks; only browsers also declare HTML as a document type.
static BOOL al_bundle_opens_html(NSBundle *bundle) {
    NSArray *docTypes = bundle.infoDictionary[@"CFBundleDocumentTypes"];
    if (![docTypes isKindOfClass:[NSArray class]]) {
        return NO;
    }
    for (NSDictionary *docType in docTypes) {
        if (![docType isKindOfClass:[NSDictionary class]]) {
            continue;
        }
        NSArray *contentTypes = docType[@"LSItemContentTypes"];
        if ([contentTypes isKindOfClass:[NSArray class]] && [contentTypes containsObject:@"public.html"]) {
            return YES;
        }
        NSArray *extensions = docType[@"CFBundleTypeExtensions"];
        if ([extensions isKindOfClass:[NSArray class]] && [extensions containsObject:@"html"]) {
            return YES;
        }
    }
    return NO;
}

static NSArray<NSURL *> *al_installed_browser_urls(void) {
    NSURL *probeURL = [NSURL URLWithString:@"https://example.com"];
    NSArray<NSURL *> *handlers = [[NSWorkspace sharedWorkspace] URLsForApplicationsToOpenURL:probeURL] ?: @[];
    NSMutableArray<NSURL *> *browsers = [NSMutableArray array];
    for (NSURL *appURL in handlers) {
        NSBundle *bundle = [NSBundle bundleWithURL:appURL];
        if (bundle && al_bundle_opens_html(bundle)) {
            [browsers addObject:appURL];
        }
    }
    return browsers;
}

int al_list_browsers(char **out_json, size_t *out_len, char **out_err) {
    @autoreleasepool {
        NSURL *probeURL = [NSURL URLWithString:@"https://example.com"];
        NSWorkspace *ws = [NSWorkspace sharedWorkspace];
        NSURL *defaultAppURL = [ws URLForApplicationToOpenURL:probeURL];
        NSString *defaultBundleID = defaultAppURL ? [NSBundle bundleWithURL:defaultAppURL].bundleIdentifier : nil;

        NSArray<NSURL *> *appURLs = al_installed_browser_urls();
        NSMutableDictionary<NSString *, NSDictionary *> *byBundle = [NSMutableDictionary dictionary];
        NSFileManager *fm = [NSFileManager defaultManager];

        for (NSURL *appURL in appURLs) {
            NSBundle *bundle = [NSBundle bundleWithURL:appURL];
            NSString *bid = bundle.bundleIdentifier;
            if (bid.length == 0 || byBundle[bid] != nil) {
                continue;
            }
            NSString *displayName = [bundle objectForInfoDictionaryKey:@"CFBundleDisplayName"];
            if (![displayName isKindOfClass:[NSString class]] || displayName.length == 0) {
                displayName = [bundle objectForInfoDictionaryKey:@"CFBundleName"];
            }
            if ((![displayName isKindOfClass:[NSString class]] || displayName.length == 0) && appURL.path.length > 0) {
                displayName = [fm displayNameAtPath:appURL.path];
            }
            if (displayName.length == 0) {
                displayName = bid;
            }
            BOOL isDefault = (defaultBundleID != nil && [bid isEqualToString:defaultBundleID]);
            byBundle[bid] = @{
                @"bundleId": bid,
                @"displayName": displayName,
                @"isDefault": @(isDefault),
            };
        }

        NSArray<NSDictionary *> *sorted = [[byBundle allValues] sortedArrayUsingComparator:^NSComparisonResult(NSDictionary *a, NSDictionary *b) {
            BOOL da = [a[@"isDefault"] boolValue];
            BOOL db = [b[@"isDefault"] boolValue];
            if (da != db) {
                return da ? NSOrderedAscending : NSOrderedDescending;
            }
            NSComparisonResult cmp = [a[@"displayName"] localizedCaseInsensitiveCompare:b[@"displayName"]];
            if (cmp != NSOrderedSame) {
                return cmp;
            }
            return [a[@"bundleId"] compare:b[@"bundleId"]];
        }];

        NSError *err = nil;
        NS_VALID_UNTIL_END_OF_SCOPE NSData *jsonData = [NSJSONSerialization dataWithJSONObject:sorted options:0 error:&err];
        if (err || !jsonData) {
            if (out_err) {
                *out_err = strdup("failed to serialize browser list");
            }
            return 0;
        }
        char *buf = (char *)malloc(jsonData.length + 1);
        if (!buf) {
            if (out_err) {
                *out_err = strdup("out of memory");
            }
            return 0;
        }
        memcpy(buf, jsonData.bytes, jsonData.length);
        buf[jsonData.length] = '\0';
        *out_json = buf;
        *out_len = jsonData.length;
        return 1;
    }
}

int al_open_external_url(const char *url_str, char **out_err) {
    @autoreleasepool {
        if (!url_str || url_str[0] == '\0') {
            if (out_err) *out_err = strdup("empty url");
            return 0;
        }
        size_t rawLen = strlen(url_str);
        if (rawLen > kALMaxURLBytes) {
            if (out_err) *out_err = strdup("url exceeds maximum length");
            return 0;
        }
        NSString *nsURL = [NSString stringWithUTF8String:url_str];
        if (!nsURL || al_contains_control_chars(nsURL)) {
            if (out_err) *out_err = strdup("invalid url encoding or control characters");
            return 0;
        }
        NSURLComponents *comps = [NSURLComponents componentsWithString:nsURL];
        if (!comps ||
            ![comps.scheme.lowercaseString isEqualToString:@"https"] ||
            comps.host.length == 0 ||
            comps.user != nil ||
            comps.password != nil ||
            comps.URL == nil) {
            if (out_err) *out_err = strdup("only valid https URLs without userinfo are permitted");
            return 0;
        }
        BOOL ok = [[NSWorkspace sharedWorkspace] openURL:comps.URL];
        if (!ok) {
            if (out_err) *out_err = strdup("NSWorkspace failed to open URL");
            return 0;
        }
        return 1;
    }
}

int al_open_bridge_url(const char *bundle_id, const char *bridge_url, int activate, char **out_err) {
    @autoreleasepool {
        if ([NSThread isMainThread]) {
            if (out_err) *out_err = strdup("bridge browser launch must not run on main thread");
            return 0;
        }
        if (!bundle_id || !bridge_url || bundle_id[0] == '\0' || bridge_url[0] == '\0') {
            if (out_err) *out_err = strdup("missing bundle id or bridge url");
            return 0;
        }
        if (strlen(bridge_url) > kALMaxURLBytes) {
            if (out_err) *out_err = strdup("bridge url exceeds maximum length");
            return 0;
        }
        NSString *nsBid = [NSString stringWithUTF8String:bundle_id];
        NSString *nsURL = [NSString stringWithUTF8String:bridge_url];
        if (!nsBid || nsBid.length == 0 || !nsURL || al_contains_control_chars(nsURL)) {
            if (out_err) *out_err = strdup("invalid bundle id or bridge url");
            return 0;
        }
        NSURLComponents *comps = [NSURLComponents componentsWithString:nsURL];
        if (!comps ||
            ![comps.scheme isEqualToString:@"http"] ||
            ![comps.host isEqualToString:@"127.0.0.1"] ||
            comps.port == nil ||
            comps.port.integerValue != 42871 ||
            comps.user != nil ||
            comps.password != nil ||
            comps.URL == nil) {
            if (out_err) *out_err = strdup("bridge url outside fixed loopback origin");
            return 0;
        }

        // Resolve bundle ID strictly against installed HTTP/HTTPS browsers so arbitrary apps cannot be launched.
        NSURL *appURL = nil;
        for (NSURL *candidate in al_installed_browser_urls()) {
            NSBundle *bundle = [NSBundle bundleWithURL:candidate];
            if (bundle.bundleIdentifier && [bundle.bundleIdentifier isEqualToString:nsBid]) {
                appURL = candidate;
                break;
            }
        }
        if (!appURL) {
            if (out_err) *out_err = strdup("selected browser bundle is not an installed web browser");
            return 0;
        }

        NSWorkspaceOpenConfiguration *cfg = [NSWorkspaceOpenConfiguration configuration];
        cfg.activates = activate != 0;

        dispatch_semaphore_t sem = dispatch_semaphore_create(0);
        __block BOOL success = NO;
        __block NSString *errText = nil;

        [[NSWorkspace sharedWorkspace] openURLs:@[comps.URL]
                           withApplicationAtURL:appURL
                                  configuration:cfg
                              completionHandler:^(NSRunningApplication * _Nullable app, NSError * _Nullable error) {
            if (error == nil && app != nil) {
                success = YES;
            } else {
                errText = error ? error.localizedDescription : @"failed to launch browser";
            }
            dispatch_semaphore_signal(sem);
        }];

        // Short, because the connect card shows its matching code only after this returns.
        // A launch error comes back well within it.
        dispatch_time_t timeout = dispatch_time(DISPATCH_TIME_NOW, (int64_t)(2 * NSEC_PER_SEC));
        if (dispatch_semaphore_wait(sem, timeout) != 0) {
            // A slow browser start is not a failure: Launch Services still delivers the URL,
            // and the page opens later. Failing here would clear the operation, so that page
            // would get 401 for its one-time token. The operation still expires on its TTL.
            return 1;
        }
        if (!success) {
            if (out_err) *out_err = al_dup_nsstring(errText ?: @"failed to launch browser");
            return 0;
        }
        return 1;
    }
}

#ifdef AL_GATE
#pragma mark - Gate Verification Helpers (compiled ONLY with -tags gate)

void al_eval_js_async(uint64_t req_id, const char *script, int app_world) {
    @autoreleasepool {
        NSString *nsScript = al_nsstring_or_default(script, @"return null;");
        dispatch_async(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            if (!ctrl || !ctrl.webView) {
                alGoEvalJSDone(req_id, 0, "webview unavailable");
                return;
            }
            [ctrl.webView callAsyncJavaScript:nsScript
                                    arguments:@{}
                                      inFrame:nil
                               inContentWorld:(app_world ? al_app_world(ctrl) : [WKContentWorld pageWorld])
                            completionHandler:^(id _Nullable result, NSError * _Nullable error) {
                if (error != nil) {
                    NS_VALID_UNTIL_END_OF_SCOPE NSString *msg = error.localizedDescription ?: @"js evaluation error";
                    alGoEvalJSDone(req_id, 0, (char *)([msg UTF8String] ?: "js evaluation error"));
                    return;
                }
                if (result == nil || result == [NSNull null]) {
                    alGoEvalJSDone(req_id, 1, "null");
                    return;
                }
                if ([result isKindOfClass:[NSString class]]) {
                    NS_VALID_UNTIL_END_OF_SCOPE NSString *strRes = (NSString *)result;
                    alGoEvalJSDone(req_id, 1, (char *)([strRes UTF8String] ?: ""));
                    return;
                }
                NSError *jsonErr = nil;
                if ([NSJSONSerialization isValidJSONObject:result]) {
                    NSData *d = [NSJSONSerialization dataWithJSONObject:result options:0 error:&jsonErr];
                    if (d && !jsonErr) {
                        NS_VALID_UNTIL_END_OF_SCOPE NSString *s = [[NSString alloc] initWithData:d encoding:NSUTF8StringEncoding];
                        alGoEvalJSDone(req_id, 1, (char *)([s UTF8String] ?: ""));
                        return;
                    }
                }
                NS_VALID_UNTIL_END_OF_SCOPE NSString *desc = [result description] ?: @"";
                alGoEvalJSDone(req_id, 1, (char *)([desc UTF8String] ?: ""));
            }];
        });
    }
}

void al_get_security_stats(ALSecurityStats *out_stats) {
    if (!out_stats) {
        return;
    }
    dispatch_sync(dispatch_get_main_queue(), ^{
        if (gShellController) {
            *out_stats = gShellController.stats;
        } else {
            memset(out_stats, 0, sizeof(*out_stats));
        }
    });
}

// Sets the app appearance (0 system, 1 light, 2 dark) so the page's prefers-color-scheme follows.
void al_probe_set_appearance(int mode) {
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSAppearance *appearance = nil;
        if (mode == 1) {
            appearance = [NSAppearance appearanceNamed:NSAppearanceNameAqua];
        } else if (mode == 2) {
            appearance = [NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
        }
        NSApp.appearance = appearance;
    });
}

// Renders the WebView (as WebKit draws it in the real window) to a PNG inside the container.
int al_probe_snapshot(const char *path) {
    NSString *nsPath = path ? [NSString stringWithUTF8String:path] : nil;
    if (!nsPath) {
        return 0;
    }
    dispatch_semaphore_t done = dispatch_semaphore_create(0);
    __block int ok = 0;
    dispatch_async(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        if (!ctrl.webView) {
            dispatch_semaphore_signal(done);
            return;
        }
        WKSnapshotConfiguration *cfg = [[WKSnapshotConfiguration alloc] init];
        cfg.afterScreenUpdates = YES;
        [ctrl.webView takeSnapshotWithConfiguration:cfg completionHandler:^(NSImage *image, NSError *error) {
            if (image && !error) {
                CGImageRef cg = [image CGImageForProposedRect:NULL context:nil hints:nil];
                NSBitmapImageRep *rep = cg ? [[NSBitmapImageRep alloc] initWithCGImage:cg] : nil;
                NSData *png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
                ok = (png && [png writeToFile:nsPath atomically:YES]) ? 1 : 0;
            }
            dispatch_semaphore_signal(done);
        }];
    });
    dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 10 * NSEC_PER_SEC));
    return ok;
}

// Compiles the dev-mode rule list (never installed by gate builds) so the gate catches rules
// WebKit refuses, which would otherwise surface only as a fatal alert in -tags dev.
int al_probe_compile_dev_rules(int dev_port) {
    dispatch_semaphore_t done = dispatch_semaphore_create(0);
    __block int ok = 0;
    NSString *ident = @"accesslayer-network-block-devcheck";
    dispatch_async(dispatch_get_main_queue(), ^{
        [[WKContentRuleListStore defaultStore]
            compileContentRuleListForIdentifier:ident
                         encodedContentRuleList:al_network_rules(dev_port)
                              completionHandler:^(WKContentRuleList *list, NSError *error) {
            ok = (list != nil && error == nil) ? 1 : 0;
            [[WKContentRuleListStore defaultStore] removeContentRuleListForIdentifier:ident completionHandler:^(NSError *e) { (void)e; }];
            dispatch_semaphore_signal(done);
        }];
    });
    dispatch_semaphore_wait(done, dispatch_time(DISPATCH_TIME_NOW, 10 * NSEC_PER_SEC));
    return ok;
}

// Returns the WebContent process ID (WebKit SPI) so the unsandboxed gate script can kill it:
// App Sandbox correctly denies the app signalling that process itself.
int al_probe_web_content_pid(void) {
    __block int pid = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        SEL pidSel = NSSelectorFromString(@"_webProcessIdentifier");
        if (ctrl.webView && [ctrl.webView respondsToSelector:pidSel]) {
            pid_t (*getPid)(id, SEL) = (pid_t (*)(id, SEL))[ctrl.webView methodForSelector:pidSel];
            pid = (int)getPid(ctrl.webView, pidSel);
        }
    });
    return pid;
}

int al_probe_drag_rejection(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        if (!ctrl || !ctrl.webView) {
            return;
        }
        [ctrl.webView registerForDraggedTypes:@[NSPasteboardTypeURL, NSPasteboardTypeFileURL]];
        id<NSDraggingInfo> dummy = (id<NSDraggingInfo> _Nonnull)nil;
        NSDragOperation op1 = [ctrl.webView draggingEntered:dummy];
        NSDragOperation op2 = [ctrl.webView draggingUpdated:dummy];
        BOOL prep = [ctrl.webView prepareForDragOperation:dummy];
        BOOL perf = [ctrl.webView performDragOperation:dummy];
        BOOL periodic = [ctrl.webView wantsPeriodicDraggingUpdates];
        NSUInteger types = ctrl.webView.registeredDraggedTypes.count;
        ok = (op1 == NSDragOperationNone && op2 == NSDragOperationNone &&
              !prep && !perf && !periodic && types == 0) ? 1 : 0;
    });
    return ok;
}

int al_send_edit_action(const char *selector_name) {
    @autoreleasepool {
        NSString *selStr = al_nsstring_or_default(selector_name, @"");
        __block int ok = 0;
        dispatch_sync(dispatch_get_main_queue(), ^{
            ALShellController *ctrl = gShellController;
            if (!ctrl || !ctrl.window || !ctrl.webView) {
                return;
            }
            [NSApp activateIgnoringOtherApps:YES];
            [ctrl.window makeKeyAndOrderFront:nil];
            [ctrl.window makeFirstResponder:ctrl.webView];
            SEL sel = NSSelectorFromString(selStr);
            if (!sel) {
                return;
            }
            if ([NSApp sendAction:sel to:nil from:nil]) {
                ok = 1;
            } else if (ctrl.window.firstResponder && [ctrl.window.firstResponder tryToPerform:sel with:nil]) {
                ok = 1;
            }
        });
        return ok;
    }
}

int al_probe_file_panel_delegate(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        if (!ctrl || !ctrl.webView) {
            return;
        }
        __block BOOL called = NO;
        __block BOOL gotNil = NO;
        WKOpenPanelParameters *noParams = (WKOpenPanelParameters * _Nonnull)nil;
        WKFrameInfo *noFrame = (WKFrameInfo * _Nonnull)nil;
        [ctrl webView:ctrl.webView
            runOpenPanelWithParameters:noParams
                      initiatedByFrame:noFrame
                     completionHandler:^(NSArray<NSURL *> * _Nullable URLs) {
            called = YES;
            gotNil = (URLs == nil);
        }];
        ok = (called && gotNil) ? 1 : 0;
    });
    return ok;
}

int al_probe_popup_delegate(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        if (!ctrl || !ctrl.webView) {
            return;
        }
        WKNavigationAction *noNav = (WKNavigationAction * _Nonnull)nil;
        WKWindowFeatures *noFeatures = (WKWindowFeatures * _Nonnull)nil;
        WKWebView *popup = [ctrl webView:ctrl.webView
          createWebViewWithConfiguration:ctrl.webView.configuration
                     forNavigationAction:noNav
                          windowFeatures:noFeatures];
        ok = (popup == nil) ? 1 : 0;
    });
    return ok;
}

int al_probe_js_dialogs_delegate(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        ALShellController *ctrl = gShellController;
        if (!ctrl || !ctrl.webView) {
            return;
        }
        __block BOOL alertDone = NO;
        __block BOOL confirmDone = NO;
        __block BOOL confirmVal = YES;
        __block BOOL promptDone = NO;
        __block BOOL promptNil = NO;
        WKFrameInfo *noFrame = (WKFrameInfo * _Nonnull)nil;

        [ctrl webView:ctrl.webView
            runJavaScriptAlertPanelWithMessage:@"spoof"
                              initiatedByFrame:noFrame
                             completionHandler:^{ alertDone = YES; }];
        [ctrl webView:ctrl.webView
            runJavaScriptConfirmPanelWithMessage:@"spoof"
                                initiatedByFrame:noFrame
                               completionHandler:^(BOOL res) { confirmDone = YES; confirmVal = res; }];
        [ctrl webView:ctrl.webView
            runJavaScriptTextInputPanelWithPrompt:@"spoof"
                                      defaultText:@"x"
                                 initiatedByFrame:noFrame
                                completionHandler:^(NSString * _Nullable res) { promptDone = YES; promptNil = (res == nil); }];

        ok = (alertDone && confirmDone && !confirmVal && promptDone && promptNil) ? 1 : 0;
    });
    return ok;
}

int al_probe_context_menu_filter(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSMenu *menu = [[NSMenu alloc] initWithTitle:@"Context"];
        [menu addItemWithTitle:@"Reload" action:@selector(reload:) keyEquivalent:@""];
        [menu addItemWithTitle:@"Inspect Element" action:NSSelectorFromString(@"inspectElement:") keyEquivalent:@""];
        [menu addItemWithTitle:@"Copy" action:@selector(copy:) keyEquivalent:@""];
        [menu addItemWithTitle:@"Paste" action:@selector(paste:) keyEquivalent:@""];
        al_filter_context_menu(menu);
        BOOL hasCopy = NO;
        BOOL hasPaste = NO;
        BOOL hasDisallowed = NO;
        for (NSMenuItem *item in menu.itemArray) {
            if (item.action == @selector(copy:)) hasCopy = YES;
            else if (item.action == @selector(paste:)) hasPaste = YES;
            else hasDisallowed = YES;
        }
        ok = (hasCopy && hasPaste && !hasDisallowed && menu.itemArray.count == 2) ? 1 : 0;
    });
    return ok;
}

int al_probe_edit_menu_wiring(void) {
    __block int ok = 0;
    dispatch_sync(dispatch_get_main_queue(), ^{
        NSMenu *mainMenu = [NSApp mainMenu];
        if (!mainMenu) {
            return;
        }
        NSMenu *editMenu = [mainMenu itemWithTitle:@"Edit"].submenu;
        if (!editMenu) {
            return;
        }
        SEL required[] = {
            @selector(undo:),
            @selector(redo:),
            @selector(cut:),
            @selector(copy:),
            @selector(paste:),
            @selector(selectAll:)
        };
        int found = 0;
        for (size_t i = 0; i < sizeof(required) / sizeof(required[0]); i++) {
            for (NSMenuItem *item in editMenu.itemArray) {
                if (item.action == required[i] && item.target == nil) {
                    found++;
                    break;
                }
            }
        }
        ok = (found == 6) ? 1 : 0;
    });
    return ok;
}
#endif

// Receipts open in Preview, where the user saves a copy: the app writes no user file
// itself, as its only file entitlement is user-selected read (DA-31). The PDF goes to the
// app container's temporary folder. Runs on the main thread.
static int ALOpenPDF(NSString *fileName, NSData *pdf) {
    NSURL *url = [[NSURL fileURLWithPath:NSTemporaryDirectory() isDirectory:YES] URLByAppendingPathComponent:fileName.lastPathComponent];
    if (fileName.lastPathComponent.length == 0 || pdf.length == 0 || ![pdf writeToURL:url options:NSDataWritingAtomic error:nil]) {
        return -1;
    }
    NSWorkspace *ws = [NSWorkspace sharedWorkspace];
    NSURL *preview = [ws URLForApplicationWithBundleIdentifier:@"com.apple.Preview"];
    if (preview) {
        [ws openURLs:@[ url ] withApplicationAtURL:preview configuration:[NSWorkspaceOpenConfiguration configuration] completionHandler:nil];
        return 0;
    }
    return [ws openURL:url] ? 0 : -1;
}

static int ALOnMain(int (^work)(void)) {
    if ([NSThread isMainThread]) {
        return work();
    }
    __block int rc = -1;
    dispatch_sync(dispatch_get_main_queue(), ^{ rc = work(); });
    return rc;
}

// al_open_receipt_pdf opens the plain-text receipt as a one-page PDF.
int al_open_receipt_pdf(const char *name, const char *text) {
    NSString *fileName = [NSString stringWithUTF8String:name];
    NSString *body = [NSString stringWithUTF8String:text];
    if (fileName == nil || body == nil) {
        return -1;
    }
    return ALOnMain(^int {
        NSTextView *tv = [[NSTextView alloc] initWithFrame:NSMakeRect(0, 0, 612, 792)];
        tv.appearance = [NSAppearance appearanceNamed:NSAppearanceNameAqua];
        tv.drawsBackground = YES;
        tv.backgroundColor = NSColor.whiteColor;
        tv.textContainerInset = NSMakeSize(48, 48);
        tv.string = body;
        tv.font = [NSFont monospacedSystemFontOfSize:11 weight:NSFontWeightRegular];
        tv.textColor = NSColor.blackColor;
        return ALOpenPDF(fileName, [tv dataWithPDFInsideRect:tv.bounds]);
    });
}

static NSColor *ALRGB(unsigned hex) {
    return [NSColor colorWithSRGBRed:((hex >> 16) & 0xff) / 255.0 green:((hex >> 8) & 0xff) / 255.0 blue:(hex & 0xff) / 255.0 alpha:1];
}

static NSString *ALField(NSDictionary *d, NSString *key) {
    id v = d[key];
    return [v isKindOfClass:NSString.class] ? v : @"";
}

// ALReceiptView lays out the core's receipt document like the app's printed receipt: logo and
// network, the parties, the description and amount table, the on-chain facts, the hash. With
// drawing off it only measures, so the page is exactly as tall as the receipt.
@interface ALReceiptView : NSView
@property(nonatomic, copy) NSDictionary *doc;
- (CGFloat)layoutDrawing:(BOOL)draw;
@end

@implementation ALReceiptView {
    BOOL _draw;
}

- (BOOL)isFlipped {
    return YES;
}

- (CGFloat)text:(NSString *)s font:(NSFont *)font color:(NSColor *)color kern:(CGFloat)kern rect:(NSRect)r align:(NSTextAlignment)align {
    NSMutableParagraphStyle *ps = [[NSMutableParagraphStyle alloc] init];
    ps.alignment = align;
    ps.lineBreakMode = NSLineBreakByCharWrapping;
    NSAttributedString *a = [[NSAttributedString alloc] initWithString:s ?: @"" attributes:@{
        NSFontAttributeName : font, NSForegroundColorAttributeName : color, NSKernAttributeName : @(kern), NSParagraphStyleAttributeName : ps
    }];
    NSRect b = [a boundingRectWithSize:NSMakeSize(r.size.width, CGFLOAT_MAX) options:NSStringDrawingUsesLineFragmentOrigin];
    CGFloat h = ceil(b.size.height);
    if (_draw) {
        [a drawWithRect:NSMakeRect(r.origin.x, r.origin.y, r.size.width, h) options:NSStringDrawingUsesLineFragmentOrigin];
    }
    return h;
}

- (void)lineAt:(CGFloat)y from:(CGFloat)x width:(CGFloat)w dashed:(BOOL)dashed {
    if (!_draw) {
        return;
    }
    NSBezierPath *p = [NSBezierPath bezierPath];
    [p moveToPoint:NSMakePoint(x, y + 0.5)];
    [p lineToPoint:NSMakePoint(x + w, y + 0.5)];
    p.lineWidth = 1;
    if (dashed) {
        CGFloat dash[2] = {4, 3};
        [p setLineDash:dash count:2 phase:0];
    }
    [(dashed ? ALRGB(0xC9CDD3) : ALRGB(0xE6E8EB)) setStroke];
    [p stroke];
}

// Draws the current Verity mark on native receipts.
- (void)logoAt:(NSPoint)o height:(CGFloat)h {
    if (!_draw) return;
    CGFloat k = h / 127.0;
    [ALRGB(0x1668FF) setFill];
    {
        static const CGFloat points[][2] = {
            {126.07, 6.5},
            {199.0, 45.94},
            {199.0, 58.44},
            {125.86, 20.01},
            {122.47, 18.38},
            {119.01, 16.99},
            {115.48, 15.86},
            {111.9, 14.97},
            {108.28, 14.34},
            {104.63, 13.95},
            {100.97, 13.81},
            {97.31, 13.92},
            {93.65, 14.27},
            {90.03, 14.88},
            {86.44, 15.73},
            {82.9, 16.84},
            {79.43, 18.19},
            {76.03, 19.79},
            {14.5, 51.44},
            {75.62, 81.83},
            {79.06, 83.39},
            {82.59, 84.7},
            {86.17, 85.76},
            {89.8, 86.57},
            {93.47, 87.12},
            {97.15, 87.41},
            {100.85, 87.46},
            {104.53, 87.25},
            {108.2, 86.79},
            {111.84, 86.08},
            {115.43, 85.12},
            {118.97, 83.9},
            {122.43, 82.44},
            {125.8, 80.72},
            {152.5, 65.94},
            {159.5, 61.94},
            {172.5, 70.44},
            {167.0, 73.44},
            {125.53, 96.06},
            {122.19, 97.74},
            {118.76, 99.17},
            {115.27, 100.36},
            {111.72, 101.3},
            {108.12, 101.99},
            {104.5, 102.44},
            {100.85, 102.64},
            {97.2, 102.6},
            {93.56, 102.31},
            {89.94, 101.77},
            {86.35, 100.99},
            {82.8, 99.96},
            {79.32, 98.68},
            {75.91, 97.15},
            {0.0, 59.94},
            {0.0, 44.94},
            {75.66, 5.99},
            {79.1, 4.37},
            {82.62, 3.0},
            {86.21, 1.89},
            {89.84, 1.04},
            {93.52, 0.44},
            {97.22, 0.09},
            {100.93, 0.0},
            {104.64, 0.17},
            {108.33, 0.59},
            {111.99, 1.26},
            {115.61, 2.19},
            {119.17, 3.37},
            {122.66, 4.81},
        };
        NSBezierPath *path = [NSBezierPath bezierPath];
        for (NSUInteger j = 0; j < sizeof(points) / sizeof(points[0]); j++) {
            NSPoint point = NSMakePoint(o.x + points[j][0] * k, o.y + points[j][1] * k);
            if (j == 0) [path moveToPoint:point]; else [path lineToPoint:point];
        }
        [path closePath];
        [path fill];
    }
    {
        static const CGFloat points[][2] = {
            {199.0, 70.44},
            {125.66, 31.55},
            {122.18, 29.86},
            {118.62, 28.44},
            {114.98, 27.28},
            {111.3, 26.38},
            {107.57, 25.74},
            {103.81, 25.37},
            {100.04, 25.26},
            {96.28, 25.41},
            {92.52, 25.83},
            {88.8, 26.51},
            {85.13, 27.45},
            {81.51, 28.66},
            {77.96, 30.12},
            {74.5, 31.85},
            {23.0, 59.94},
            {35.0, 65.94},
            {74.28, 45.09},
            {77.77, 43.4},
            {81.34, 41.97},
            {84.98, 40.81},
            {88.68, 39.91},
            {92.41, 39.27},
            {96.18, 38.9},
            {99.95, 38.79},
            {103.73, 38.95},
            {107.48, 39.37},
            {111.21, 40.05},
            {114.9, 41.0},
            {118.52, 42.21},
            {122.07, 43.69},
            {125.54, 45.43},
            {184.0, 77.44},
            {122.82, 107.67},
            {119.56, 109.15},
            {116.24, 110.4},
            {112.86, 111.43},
            {109.43, 112.23},
            {105.97, 112.8},
            {102.48, 113.14},
            {98.99, 113.26},
            {95.49, 113.15},
            {92.01, 112.82},
            {88.55, 112.26},
            {85.12, 111.47},
            {81.73, 110.46},
            {78.4, 109.22},
            {75.14, 107.76},
            {0.0, 70.94},
            {0.0, 83.44},
            {75.46, 121.17},
            {78.68, 122.65},
            {81.97, 123.91},
            {85.32, 124.95},
            {88.71, 125.76},
            {92.14, 126.36},
            {95.59, 126.72},
            {99.06, 126.87},
            {102.53, 126.79},
            {105.99, 126.5},
            {109.43, 125.97},
            {112.84, 125.23},
            {116.21, 124.26},
            {119.52, 123.07},
            {122.78, 121.65},
            {199.0, 85.44},
        };
        NSBezierPath *path = [NSBezierPath bezierPath];
        for (NSUInteger j = 0; j < sizeof(points) / sizeof(points[0]); j++) {
            NSPoint point = NSMakePoint(o.x + points[j][0] * k, o.y + points[j][1] * k);
            if (j == 0) [path moveToPoint:point]; else [path lineToPoint:point];
        }
        [path closePath];
        [path fill];
    }
}

- (CGFloat)layoutDrawing:(BOOL)draw {
    _draw = draw;
    NSDictionary *d = self.doc;
    const CGFloat W = self.frame.size.width, M = 32, CW = W - 2 * M;
    NSColor *ink = ALRGB(0x111317), *mid = ALRGB(0x5F646C), *faint = ALRGB(0x8E939B);
    NSFont *label = [NSFont systemFontOfSize:8 weight:NSFontWeightMedium];
    NSFont *mono = [NSFont monospacedSystemFontOfSize:8.5 weight:NSFontWeightRegular];
    if (draw) {
        [NSColor.whiteColor setFill];
        NSRectFill(self.bounds);
        [ALRGB(0x1668FF) setFill];
        NSRectFill(NSMakeRect(0, 0, W, 4));
    }
    CGFloat y = M;

    // Logo, name and network.
    [self logoAt:NSMakePoint(M, y + 4) height:20];
    [self text:@"Verity" font:[NSFont systemFontOfSize:20 weight:NSFontWeightSemibold] color:ink kern:0 rect:NSMakeRect(M + 42, y + 1, 160, 30) align:NSTextAlignmentLeft];
    [self text:ALField(d, @"network") font:[NSFont systemFontOfSize:11] color:mid kern:0 rect:NSMakeRect(M, y, CW, 20) align:NSTextAlignmentRight];
    [self text:ALField(d, @"chain") font:label color:faint kern:0.6 rect:NSMakeRect(M, y + 16, CW, 20) align:NSTextAlignmentRight];
    y += 46;

    // Title and status.
    [self text:@"PAYMENT RECEIPT" font:label color:faint kern:1.2 rect:NSMakeRect(M, y + 4, CW, 14) align:NSTextAlignmentLeft];
    BOOL ok = [d[@"successful"] boolValue];
    NSFont *pillFont = [NSFont systemFontOfSize:9 weight:NSFontWeightSemibold];
    NSString *status = ALField(d, @"status");
    CGFloat pw = ceil([status sizeWithAttributes:@{NSFontAttributeName : pillFont}].width) + 18;
    if (draw) {
        NSRect pill = NSMakeRect(W - M - pw, y, pw, 18);
        [(ok ? ALRGB(0xE3F6EE) : ALRGB(0xFDE8E8)) setFill];
        [[NSBezierPath bezierPathWithRoundedRect:pill xRadius:9 yRadius:9] fill];
    }
    [self text:status font:pillFont color:(ok ? ALRGB(0x0E8A5F) : ALRGB(0xC23434)) kern:0 rect:NSMakeRect(W - M - pw, y + 3.5, pw, 14) align:NSTextAlignmentCenter];
    y += 30;

    // From and to.
    const CGFloat P = 14, col = (CW - 2 * P - 16) / 2;
    CGFloat boxTop = y, colH = 0;
    NSArray *parties = @[ @[ @"[ FROM ]", @"fromLabel", @"fromAddress" ], @[ @"[ TO ]", @"toLabel", @"toAddress" ] ];
    for (NSUInteger i = 0; i < 2; i++) {
        CGFloat x = M + P + i * (col + 16), cy = boxTop + P;
        cy += [self text:parties[i][0] font:label color:faint kern:0.8 rect:NSMakeRect(x, cy, col, 12) align:NSTextAlignmentLeft] + 5;
        cy += [self text:ALField(d, parties[i][1]) font:[NSFont systemFontOfSize:12 weight:NSFontWeightSemibold] color:ink kern:0 rect:NSMakeRect(x, cy, col, 40) align:NSTextAlignmentLeft] + 3;
        cy += [self text:ALField(d, parties[i][2]) font:mono color:mid kern:0 rect:NSMakeRect(x, cy, col, 60) align:NSTextAlignmentLeft];
        colH = MAX(colH, cy - boxTop);
    }
    // The box is drawn under its text: measure first, then fill and draw again on top.
    if (draw) {
        [ALRGB(0xF4F5F7) setFill];
        [[NSBezierPath bezierPathWithRoundedRect:NSMakeRect(M, boxTop, CW, colH + P) xRadius:8 yRadius:8] fill];
        for (NSUInteger i = 0; i < 2; i++) {
            CGFloat x = M + P + i * (col + 16), cy = boxTop + P;
            cy += [self text:parties[i][0] font:label color:faint kern:0.8 rect:NSMakeRect(x, cy, col, 12) align:NSTextAlignmentLeft] + 5;
            cy += [self text:ALField(d, parties[i][1]) font:[NSFont systemFontOfSize:12 weight:NSFontWeightSemibold] color:ink kern:0 rect:NSMakeRect(x, cy, col, 40) align:NSTextAlignmentLeft] + 3;
            [self text:ALField(d, parties[i][2]) font:mono color:mid kern:0 rect:NSMakeRect(x, cy, col, 60) align:NSTextAlignmentLeft];
        }
    }
    y = boxTop + colH + P + 24;

    // Description and amount.
    [self text:@"DESCRIPTION" font:label color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 12) align:NSTextAlignmentLeft];
    [self text:@"AMOUNT" font:label color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 12) align:NSTextAlignmentRight];
    y += 16;
    [self lineAt:y from:M width:CW dashed:NO];
    y += 12;
    NSArray *lines = [d[@"lines"] isKindOfClass:NSArray.class] ? d[@"lines"] : @[];
    NSFont *row = [NSFont systemFontOfSize:11.5];
    for (id item in lines) {
        if (![item isKindOfClass:NSDictionary.class]) {
            continue;
        }
        CGFloat h1 = [self text:ALField(item, @"description") font:row color:ink kern:0 rect:NSMakeRect(M, y, CW * 0.45, 40) align:NSTextAlignmentLeft];
        CGFloat h2 = [self text:ALField(item, @"amount") font:row color:ink kern:0 rect:NSMakeRect(M + CW * 0.45, y, CW * 0.55, 40) align:NSTextAlignmentRight];
        y += MAX(h1, h2) + 10;
    }
    NSString *total = ALField(d, @"total");
    if (total.length) {
        [self lineAt:y from:M width:CW dashed:NO];
        y += 10;
        NSFont *bold = [NSFont systemFontOfSize:12.5 weight:NSFontWeightSemibold];
        [self text:@"Total" font:bold color:ink kern:0 rect:NSMakeRect(M, y, CW, 20) align:NSTextAlignmentLeft];
        y += [self text:total font:bold color:ink kern:0 rect:NSMakeRect(M, y, CW, 20) align:NSTextAlignmentRight] + 10;
    }
    y += 4;
    [self lineAt:y from:M width:CW dashed:NO];
    y += 18;

    // Details: one list on the same edges as the amount table.
    y += [self text:@"[ DETAILS ]" font:label color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 12) align:NSTextAlignmentLeft] + 10;
    NSFont *value = [NSFont systemFontOfSize:10.5 weight:NSFontWeightMedium];
    for (NSArray *kv in @[ @[ @"BLOCK", @"block" ], @[ @"GAS PRICE", @"gas" ], @[ @"CONFIRMATIONS", @"confirmations" ], @[ @"PAID BY", @"paidBy" ] ]) {
        [self text:kv[0] font:label color:faint kern:0.6 rect:NSMakeRect(M, y + 2, CW * 0.4, 12) align:NSTextAlignmentLeft];
        y += [self text:ALField(d, kv[1]) font:value color:ink kern:0 rect:NSMakeRect(M + CW * 0.4, y, CW * 0.6, 30) align:NSTextAlignmentRight] + 9;
    }
    y += 10;

    // Transaction hash and notes.
    y += [self text:@"TRANSACTION HASH" font:label color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 12) align:NSTextAlignmentLeft] + 6;
    y += [self text:ALField(d, @"txHash") font:[NSFont monospacedSystemFontOfSize:8.2 weight:NSFontWeightRegular] color:ink kern:0 rect:NSMakeRect(M, y, CW, 60) align:NSTextAlignmentLeft] + 10;
    NSString *note = ALField(d, @"note");
    if (note.length) {
        y += [self text:@"PRIVATE NOTE" font:label color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 12) align:NSTextAlignmentLeft] + 6;
        y += [self text:note font:[NSFont systemFontOfSize:10.5] color:ink kern:0 rect:NSMakeRect(M, y, CW, 200) align:NSTextAlignmentLeft] + 10;
    }

    // Footer.
    y += 8;
    [self lineAt:y from:M width:CW dashed:YES];
    y += 14;
    y += [self text:ALField(d, @"footer") font:[NSFont systemFontOfSize:7.5 weight:NSFontWeightMedium] color:faint kern:0.8 rect:NSMakeRect(M, y, CW, 30) align:NSTextAlignmentCenter];
    return ceil(y + M);
}

- (void)drawRect:(NSRect)dirtyRect {
    [self layoutDrawing:YES];
}
@end

// al_open_receipt_doc lays out the core's receipt document (JSON) as a receipt-shaped PDF page
// and opens it in Preview.
int al_open_receipt_doc(const char *name, const char *json) {
    NSString *fileName = [NSString stringWithUTF8String:name];
    NSData *raw = [NSData dataWithBytes:json length:strlen(json)];
    NSDictionary *doc = [NSJSONSerialization JSONObjectWithData:raw options:0 error:nil];
    if (fileName == nil || ![doc isKindOfClass:NSDictionary.class]) {
        return -1;
    }
    return ALOnMain(^int {
        ALReceiptView *v = [[ALReceiptView alloc] initWithFrame:NSMakeRect(0, 0, 420, 600)];
        v.appearance = [NSAppearance appearanceNamed:NSAppearanceNameAqua];
        v.doc = doc;
        [v setFrameSize:NSMakeSize(420, [v layoutDrawing:NO])];
        return ALOpenPDF(fileName, [v dataWithPDFInsideRect:v.bounds]);
    });
}

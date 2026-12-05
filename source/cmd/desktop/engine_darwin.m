// Background Railgun engine host (DA-54).
//
// A hidden WKWebView (on macOS 13 inside an invisible off-screen window, so WebKit does
// not suspend it; on macOS 14 and later in no window) loads only the loopback wallet bridge
// page http://127.0.0.1:42871/engine with a one-time token in the fragment. The page runs
// the Railgun engine and talks only to that origin (the bridge serves it with the bridge
// CSP). The view has its own persistent website data store, so the engine's Merkle tree
// cache survives restarts; the main app window keeps its non-persistent store.

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#include <stdlib.h>
#include <string.h>
#include "shell_darwin.h"

static NSString *const kALEnginePrefix = @"http://127.0.0.1:42871/engine#";

// kALWebRTCLockScript is the shell's WebRTC lock (shell_darwin.m).
extern NSString *const kALWebRTCLockScript;
// Fixed identifier of the engine's website data store (macOS 14 and later).
static NSString *const kALEngineStoreID = @"6A1E4C2B-9F3D-4B7A-8E21-5C0D9B3F7A64";

// Content rule list: block all network loads except the loopback Railgun engine and proxy
// routes on 127.0.0.1:42871 (defense in depth alongside BridgeCSP; no regex disjunctions).
static NSString *const kALEngineNetworkRules =
    @"[{\"trigger\":{\"url-filter\":\".*\"},\"action\":{\"type\":\"block\"}},"
    @"{\"trigger\":{\"url-filter\":\"^http://127\\\\.0\\\\.0\\\\.1:42871/engine\"},\"action\":{\"type\":\"ignore-previous-rules\"}},"
    @"{\"trigger\":{\"url-filter\":\"^http://127\\\\.0\\\\.0\\\\.1:42871/railgun\"},\"action\":{\"type\":\"ignore-previous-rules\"}}]";

static BOOL al_is_engine_page_url(NSURL *u) {
    return u != nil &&
        [u.scheme isEqualToString:@"http"] && [u.host isEqualToString:@"127.0.0.1"] &&
        u.port != nil && u.port.integerValue == 42871 && [u.path isEqualToString:@"/engine"];
}

@interface ALEngineHost : NSObject <WKNavigationDelegate, WKUIDelegate>
@property (nonatomic, strong) WKWebView *webView;
@property (nonatomic, assign) NSUInteger loadGen;
@property (nonatomic, assign) BOOL rulesInstalled;
// macOS 13 only: an invisible off-screen window, so WebKit does not treat the view as
// hidden and throttle or suspend its timers.
@property (nonatomic, strong) NSWindow *holder;
@end

@implementation ALEngineHost

// Only the engine page itself may load, in the main frame.
- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationAction:(WKNavigationAction *)action
                    decisionHandler:(void (^)(WKNavigationActionPolicy))decisionHandler {
    (void)webView;
    BOOL ok = action.targetFrame != nil && action.targetFrame.isMainFrame &&
        al_is_engine_page_url(action.request.URL);
    decisionHandler(ok ? WKNavigationActionPolicyAllow : WKNavigationActionPolicyCancel);
}

- (void)webView:(WKWebView *)webView
    decidePolicyForNavigationResponse:(WKNavigationResponse *)navigationResponse
                      decisionHandler:(void (^)(WKNavigationResponsePolicy))decisionHandler {
    (void)webView;
    BOOL ok = navigationResponse.isForMainFrame &&
        al_is_engine_page_url(navigationResponse.response.URL);
    decisionHandler(ok ? WKNavigationResponsePolicyAllow : WKNavigationResponsePolicyCancel);
}

// No popups.
- (WKWebView *)webView:(WKWebView *)webView
    createWebViewWithConfiguration:(WKWebViewConfiguration *)configuration
               forNavigationAction:(WKNavigationAction *)navigationAction
                    windowFeatures:(WKWindowFeatures *)windowFeatures {
    (void)webView;
    (void)configuration;
    (void)navigationAction;
    (void)windowFeatures;
    return nil;
}

- (void)webView:(WKWebView *)webView
    runOpenPanelWithParameters:(WKOpenPanelParameters *)parameters
              initiatedByFrame:(WKFrameInfo *)frame
             completionHandler:(void (^)(NSArray<NSURL *> * _Nullable URLs))completionHandler {
    (void)webView;
    (void)parameters;
    (void)frame;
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
    decisionHandler(WKPermissionDecisionDeny);
}

// No JavaScript dialogs: the engine page never shows UI.
- (void)webView:(WKWebView *)webView
    runJavaScriptAlertPanelWithMessage:(NSString *)message
                      initiatedByFrame:(WKFrameInfo *)frame
                     completionHandler:(void (^)(void))completionHandler {
    (void)webView;
    (void)message;
    (void)frame;
    completionHandler();
}

- (void)webView:(WKWebView *)webView
    runJavaScriptConfirmPanelWithMessage:(NSString *)message
                        initiatedByFrame:(WKFrameInfo *)frame
                       completionHandler:(void (^)(BOOL result))completionHandler {
    (void)webView;
    (void)message;
    (void)frame;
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
    completionHandler(nil);
}

// If the web content process ends, Go notices the engine stopped polling and starts a
// new page with a new token.
- (void)webViewWebContentProcessDidTerminate:(WKWebView *)webView {
    (void)webView;
}

@end

static ALEngineHost *gEngineHost = nil;

// Never dispatch_sync to the main thread here: Go calls these from a background
// goroutine, and the main thread may itself be waiting on Go during app termination.
static void al_engine_on_main(dispatch_block_t block) {
    if ([NSThread isMainThread]) {
        block();
    } else {
        dispatch_async(dispatch_get_main_queue(), block);
    }
}

static WKWebsiteDataStore *al_engine_store(void) {
    if (@available(macOS 14.0, *)) {
        NSUUID *ident = [[NSUUID alloc] initWithUUIDString:kALEngineStoreID];
        if (ident != nil) {
            return [WKWebsiteDataStore dataStoreForIdentifier:ident];
        }
    }
    // Fail closed below macOS 14.0 rather than falling back to defaultDataStore.
    return nil;
}

int al_open_engine_page(const char *engine_url, char **out_err) {
    @autoreleasepool {
        if (@available(macOS 14.0, *)) {
        } else {
            if (out_err) *out_err = strdup("Railgun engine requires macOS 14.0 or later");
            return 0;
        }
        if (engine_url == NULL) {
            if (out_err) *out_err = strdup("empty engine url");
            return 0;
        }
        NSString *s = [NSString stringWithUTF8String:engine_url];
        if (s == nil || ![s hasPrefix:kALEnginePrefix] || s.length != kALEnginePrefix.length + 64) {
            if (out_err) *out_err = strdup("engine url is not the loopback engine page");
            return 0;
        }
        NSString *token = [s substringFromIndex:kALEnginePrefix.length];
        NSCharacterSet *notHex = [[NSCharacterSet characterSetWithCharactersInString:@"0123456789abcdef"] invertedSet];
        if ([token rangeOfCharacterFromSet:notHex].location != NSNotFound) {
            if (out_err) *out_err = strdup("engine token is not lowercase hex");
            return 0;
        }
        NSURL *url = [NSURL URLWithString:s];
        if (url == nil) {
            if (out_err) *out_err = strdup("engine url does not parse");
            return 0;
        }
        al_engine_on_main(^{
            if (gEngineHost == nil) {
                gEngineHost = [[ALEngineHost alloc] init];
            }
            gEngineHost.loadGen++;
            NSUInteger gen = gEngineHost.loadGen;
            if (gEngineHost.webView == nil) {
                WKWebViewConfiguration *config = [[WKWebViewConfiguration alloc] init];
                config.websiteDataStore = al_engine_store();
                config.preferences.javaScriptCanOpenWindowsAutomatically = NO;
                config.preferences.fraudulentWebsiteWarningEnabled = NO;
                config.defaultWebpagePreferences.allowsContentJavaScript = YES;
                // WebRTC's ICE/STUN UDP bypasses the CSP and the app's egress and Tor, and this
                // page holds Railgun keys, so it loses the WebRTC constructors as the shell does.
                WKUserContentController *ucc = [[WKUserContentController alloc] init];
                [ucc addUserScript:[[WKUserScript alloc] initWithSource:kALWebRTCLockScript
                                                          injectionTime:WKUserScriptInjectionTimeAtDocumentStart
                                                       forMainFrameOnly:NO]];
                config.userContentController = ucc;
                BOOL needsHolder = YES;
                if (@available(macOS 14.0, *)) {
                    // Keep running although the view is never on screen.
                    config.preferences.inactiveSchedulingPolicy = WKInactiveSchedulingPolicyNone;
                    needsHolder = NO;
                }
                WKWebView *view = [[WKWebView alloc] initWithFrame:NSMakeRect(0, 0, 16, 16) configuration:config];
                view.navigationDelegate = gEngineHost;
                view.UIDelegate = gEngineHost;
                gEngineHost.webView = view;
                gEngineHost.rulesInstalled = NO;
                if (needsHolder) {
                    NSWindow *holder = [[NSWindow alloc] initWithContentRect:NSMakeRect(-20000, -20000, 16, 16)
                                                                   styleMask:NSWindowStyleMaskBorderless
                                                                     backing:NSBackingStoreBuffered
                                                                       defer:NO];
                    holder.releasedWhenClosed = NO;
                    holder.alphaValue = 0.0;
                    holder.ignoresMouseEvents = YES;
                    holder.excludedFromWindowsMenu = YES;
                    holder.collectionBehavior = NSWindowCollectionBehaviorTransient | NSWindowCollectionBehaviorIgnoresCycle;
                    holder.contentView = view;
                    [holder orderBack:nil];
                    gEngineHost.holder = holder;
                }
            }
            WKWebView *view = gEngineHost.webView;
            if (gEngineHost.rulesInstalled) {
                [view loadRequest:[NSURLRequest requestWithURL:url]];
                return;
            }
            [[WKContentRuleListStore defaultStore]
                compileContentRuleListForIdentifier:@"accesslayer-engine-network-block"
                             encodedContentRuleList:kALEngineNetworkRules
                                  completionHandler:^(WKContentRuleList *list, NSError *error) {
                dispatch_async(dispatch_get_main_queue(), ^{
                    if (gEngineHost == nil || gEngineHost.webView != view || gEngineHost.loadGen != gen) {
                        return;
                    }
                    if (!list || error) {
                        // Fail closed: never load the engine page without its network block list.
                        return;
                    }
                    if (!gEngineHost.rulesInstalled) {
                        [view.configuration.userContentController addContentRuleList:list];
                        gEngineHost.rulesInstalled = YES;
                    }
                    [view loadRequest:[NSURLRequest requestWithURL:url]];
                });
            }];
        });
        return 1;
    }
}

void al_close_engine_page(void) {
    al_engine_on_main(^{
        if (gEngineHost != nil) {
            gEngineHost.loadGen++;
            gEngineHost.rulesInstalled = NO;
        }
        if (gEngineHost != nil && gEngineHost.webView != nil) {
            [gEngineHost.webView stopLoading];
            gEngineHost.webView.navigationDelegate = nil;
            gEngineHost.webView.UIDelegate = nil;
            gEngineHost.webView = nil;
        }
        if (gEngineHost != nil && gEngineHost.holder != nil) {
            [gEngineHost.holder orderOut:nil];
            gEngineHost.holder.contentView = nil;
            gEngineHost.holder = nil;
        }
    });
}

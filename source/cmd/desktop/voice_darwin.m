// Voice input (DA-58): on-device speech to text for the composer.
//
// Engines:
//   apple-en-US, apple-en-IN  SFSpeechRecognizer with live partial results. Every request
//                             sets requiresOnDeviceRecognition, so it fails instead of sending
//                             audio to a server when the on-device model is missing.
//   apple-new-en-US           SpeechAnalyzer + SpeechTranscriber (macOS 26+), no hints, in the
//                             Swift library cmd/desktop/speechanalyzer (build tag "speechanalyzer").

#import <Foundation/Foundation.h>
#import <AVFoundation/AVFoundation.h>
#import <Speech/Speech.h>
#include <stdlib.h>
#include <string.h>
#include "voice_darwin.h"
#include "_cgo_export.h"

#ifdef AL_NEWAPI
// Swift library cmd/desktop/speechanalyzer/voice_newapi.swift (build tag "speechanalyzer").
typedef void (*al_newapi_emit_fn)(const char *json, long len);
extern int al_newapi_available(void);
extern int al_newapi_start(const char *engine, uint64_t session, al_newapi_emit_fn emit);
extern void al_newapi_stop(void);
extern void al_newapi_cancel(void);
#endif

static NSString *const kAppleUS = @"apple-en-US";
static NSString *const kAppleIN = @"apple-en-IN";
// SpeechAnalyzer + SpeechTranscriber, no hints (macOS 26+).
static NSString *const kAppleNew = @"apple-new-en-US";

// Longest single recording. A dictated command takes a few seconds.
static const double kMaxListenSeconds = 60.0;

static dispatch_queue_t voice_queue(void) {
    static dispatch_queue_t q;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        q = dispatch_queue_create("accesslayer.voice", DISPATCH_QUEUE_SERIAL);
    });
    return q;
}

// State below is touched only on voice_queue.
static AVAudioEngine *gEngine;
static BOOL gAnnounced;
static const double kListenAnnounceSeconds = 2.0;

// True when the buffer holds any non-zero sample. A live microphone always has some noise;
// exact zeros mean the device is not delivering audio yet.
static BOOL voice_buffer_has_signal(AVAudioPCMBuffer *buf) {
    if (buf.frameLength == 0) {
        return NO;
    }
    if (buf.floatChannelData == NULL) {
        return YES;
    }
    const float *samples = buf.floatChannelData[0];
    for (AVAudioFrameCount i = 0; i < buf.frameLength; i++) {
        if (samples[i] != 0.0f) {
            return YES;
        }
    }
    return NO;
}
static SFSpeechRecognizer *gRecognizer;
static SFSpeechAudioBufferRecognitionRequest *gAppleRequest;
static SFSpeechRecognitionTask *gAppleTask;
static NSString *gEngineID;
static uint64_t gSession;
static BOOL gStarting;
static BOOL gListening;
static BOOL gFinalSent;
static CFAbsoluteTime gStopTime;

static BOOL is_apple(NSString *engine) {
    return [engine isEqualToString:kAppleUS] || [engine isEqualToString:kAppleIN];
}

static BOOL is_apple_new(NSString *engine) {
    return [engine isEqualToString:kAppleNew];
}

static void voice_emit(NSDictionary *event) {
    NSData *data = [NSJSONSerialization dataWithJSONObject:event options:0 error:nil];
    if (data.length == 0) {
        return;
    }
    alGoVoiceEvent((char *)data.bytes, (size_t)data.length);
}

static void emit_state(NSString *engine, uint64_t session, NSString *state) {
    voice_emit(@{@"type": @"state", @"engine": engine, @"session": @(session), @"state": state});
}

// Runs on voice_queue. Sends "listening" once per session, while it is still listening.
static void announce_listening(NSString *engine, uint64_t session) {
    if (session != gSession || !gListening || gAnnounced) {
        return;
    }
    gAnnounced = YES;
    emit_state(engine, session, @"listening");
}

static void emit_error(NSString *engine, uint64_t session, NSString *message) {
    voice_emit(@{@"type": @"error", @"engine": engine, @"session": @(session), @"message": message ?: @"Voice input failed."});
    emit_state(engine, session, @"idle");
}

static NSLocale *apple_locale(NSString *engine) {
    return [NSLocale localeWithLocaleIdentifier:[engine isEqualToString:kAppleIN] ? @"en-IN" : @"en-US"];
}

// Same terms the on-device tests used as hints: token symbols and chain names.
static NSArray<NSString *> *apple_hints(void) {
    return @[@"USDC", @"USDT", @"DAI", @"ETH", @"WETH", @"LINK", @"ARB", @"OP", @"WBTC", @"UNI",
             @"Arbitrum", @"Optimism", @"Sepolia", @"Polygon"];
}

// Returns nil when the engine can run, or the reason it cannot.
static NSString *engine_unavailable_reason(NSString *engine) {
    AVAuthorizationStatus mic = [AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio];
    if (mic == AVAuthorizationStatusDenied || mic == AVAuthorizationStatusRestricted) {
        return @"Microphone access is off for Access Layer. Turn it on in System Settings > Privacy & Security > Microphone.";
    }
    if (is_apple(engine)) {
        SFSpeechRecognizerAuthorizationStatus st = [SFSpeechRecognizer authorizationStatus];
        if (st == SFSpeechRecognizerAuthorizationStatusDenied || st == SFSpeechRecognizerAuthorizationStatusRestricted) {
            return @"Speech recognition is off for Access Layer. Turn it on in System Settings > Privacy & Security > Speech Recognition.";
        }
        SFSpeechRecognizer *r = [[SFSpeechRecognizer alloc] initWithLocale:apple_locale(engine)];
        if (!r || !r.supportsOnDeviceRecognition) {
            return @"On-device recognition for this language is not installed. Turn on Dictation for it in System Settings > Keyboard, then try again.";
        }
        return nil;
    }
    if (is_apple_new(engine)) {
#ifdef AL_NEWAPI
        return al_newapi_available() ? nil : @"The new Apple speech API needs macOS 26 or later on a supported Mac.";
#else
        return @"This build has no new Apple speech API. Build with VOICE_NEWAPI_LIB_DIR set (see scripts/build-voice-newapi-lib.sh).";
#endif
    }
    return @"Unknown voice engine.";
}

int al_voice_engines_json(char **out_json, size_t *out_len) {
    @autoreleasepool {
        NSArray *specs = @[
            @[kAppleUS, @"Apple, English (US)", @YES],
            @[kAppleIN, @"Apple, English (India)", @YES],
            @[kAppleNew, @"Apple new API, English (US), no hints", @YES],
        ];
        NSMutableArray *out = [NSMutableArray array];
        for (NSArray *spec in specs) {
            NSString *reason = engine_unavailable_reason(spec[0]);
            // numberWithBool, not @(reason == nil): a comparison is an int, which JSON writes as
            // 1 or 0, and Go then refuses the whole list.
            NSMutableDictionary *e = [@{@"id": spec[0], @"label": spec[1], @"live": spec[2],
                                        @"available": [NSNumber numberWithBool:(reason == nil)]} mutableCopy];
            if (reason) {
                e[@"reason"] = reason;
            }
            [out addObject:e];
        }
        NSData *data = [NSJSONSerialization dataWithJSONObject:out options:0 error:nil];
        if (!data) {
            return 0;
        }
        char *buf = malloc(data.length);
        if (!buf) {
            return 0;
        }
        memcpy(buf, data.bytes, data.length);
        *out_json = buf;
        *out_len = data.length;
        return 1;
    }
}

static void teardown_capture(void) {
    if (gEngine) {
        [gEngine.inputNode removeTapOnBus:0];
        [gEngine stop];
        gEngine = nil;
    }
    gListening = NO;
}

static void teardown_apple(void) {
    gAppleTask = nil;
    gAppleRequest = nil;
    gRecognizer = nil;
}

#ifdef AL_NEWAPI
// Receives the Swift library's events. It forwards them to Go unchanged (Go validates them) and
// clears the listening flag when the Swift side reports idle.
static void newapi_emit(const char *json, long len) {
    if (!json || len <= 0) {
        return;
    }
    alGoVoiceEvent((char *)json, (size_t)len);
    NSDictionary *ev = [NSJSONSerialization JSONObjectWithData:[NSData dataWithBytes:json length:(NSUInteger)len]
                                                       options:0
                                                         error:nil];
    if ([ev isKindOfClass:[NSDictionary class]] && [ev[@"type"] isEqual:@"state"] && [ev[@"state"] isEqual:@"idle"]) {
        uint64_t s = [ev[@"session"] unsignedLongLongValue];
        dispatch_async(voice_queue(), ^{
            if (s == gSession && is_apple_new(gEngineID)) {
                gListening = NO;
            }
        });
    }
}
#endif

static void stop_on_queue(void);

// Runs on voice_queue after permissions are granted.
static void start_capture(NSString *engine, uint64_t session) {
    gStarting = NO;
    if (session != gSession) {
        return;
    }
    NSString *reason = engine_unavailable_reason(engine);
    if (reason) {
        emit_error(engine, session, reason);
        return;
    }
#ifdef AL_NEWAPI
    if (is_apple_new(engine)) {
        // The Swift library owns its own audio engine and reports its own states.
        gListening = YES;
        if (!al_newapi_start(engine.UTF8String, session, newapi_emit)) {
            gListening = NO;
            emit_error(engine, session, @"The new Apple speech API needs macOS 26 or later.");
        }
        return;
    }
#endif
    gEngine = [[AVAudioEngine alloc] init];
    AVAudioInputNode *input = gEngine.inputNode;
    AVAudioFormat *fmt = [input outputFormatForBus:0];
    if (fmt.sampleRate <= 0 || fmt.channelCount == 0) {
        gEngine = nil;
        emit_error(engine, session, @"No microphone input was found.");
        return;
    }

    gRecognizer = [[SFSpeechRecognizer alloc] initWithLocale:apple_locale(engine)];
    SFSpeechAudioBufferRecognitionRequest *req = [[SFSpeechAudioBufferRecognitionRequest alloc] init];
    req.shouldReportPartialResults = YES;
    // Never send audio to a server: fail instead when the on-device model is missing.
    req.requiresOnDeviceRecognition = YES;
    req.contextualStrings = apple_hints();
    req.taskHint = SFSpeechRecognitionTaskHintDictation;
    req.addsPunctuation = YES;
    gAppleRequest = req;
    gAppleTask = [gRecognizer recognitionTaskWithRequest:req resultHandler:^(SFSpeechRecognitionResult *result, NSError *error) {
        NSString *text = result.bestTranscription.formattedString ?: @"";
        BOOL isFinal = result.isFinal;
        NSString *message = error.localizedDescription;
        dispatch_async(voice_queue(), ^{
            if (session != gSession || gFinalSent) {
                return;
            }
            if (result && !isFinal) {
                voice_emit(@{@"type": @"partial", @"engine": engine, @"session": @(session), @"text": text});
                return;
            }
            gFinalSent = YES;
            teardown_capture();
            teardown_apple();
            if (result) {
                long long ms = gStopTime > 0 ? (long long)((CFAbsoluteTimeGetCurrent() - gStopTime) * 1000) : 0;
                voice_emit(@{@"type": @"final", @"engine": engine, @"session": @(session), @"text": text, @"elapsedMs": @(ms)});
                emit_state(engine, session, @"idle");
            } else {
                emit_error(engine, session, message ?: @"Speech recognition stopped.");
            }
        });
    }];
    __block BOOL heard = NO;
    [input installTapOnBus:0 bufferSize:1024 format:fmt block:^(AVAudioPCMBuffer *buf, AVAudioTime *when) {
        (void)when;
        [req appendAudioPCMBuffer:buf];
        if (!heard && voice_buffer_has_signal(buf)) {
            heard = YES;
            dispatch_async(voice_queue(), ^{
                announce_listening(engine, session);
            });
        }
    }];

    [gEngine prepare];
    NSError *startErr = nil;
    if (![gEngine startAndReturnError:&startErr]) {
        teardown_capture();
        teardown_apple();
        emit_error(engine, session, startErr.localizedDescription ?: @"Could not start the microphone.");
        return;
    }
    gListening = YES;
    gStopTime = 0;
    gAnnounced = NO;
    // "listening" waits for the first buffer with sound in it, or kListenAnnounceSeconds.
    // The engine starts at once, but a Bluetooth headset (AirPods) switches to its microphone
    // profile first and delivers silence until then; showing "listening" at start made the
    // user's first words fall into that gap.
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(kListenAnnounceSeconds * NSEC_PER_SEC)), voice_queue(), ^{
        announce_listening(engine, session);
    });
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(kMaxListenSeconds * NSEC_PER_SEC)), voice_queue(), ^{
        if (session == gSession && gListening) {
            stop_on_queue();
        }
    });
}

int al_voice_start(const char *cEngine, char **out_err) {
    @autoreleasepool {
        NSString *engine = cEngine ? [NSString stringWithUTF8String:cEngine] : nil;
        if (!engine || !(is_apple(engine) || is_apple_new(engine))) {
            if (out_err) {
                *out_err = strdup("unknown voice engine");
            }
            return 0;
        }
        __block NSString *refusal = nil;
        __block uint64_t session = 0;
        dispatch_sync(voice_queue(), ^{
            if (gListening || gStarting) {
                refusal = @"Voice input is already listening.";
                return;
            }
            gStarting = YES;
            gFinalSent = NO;
            gEngineID = engine;
            session = ++gSession;
        });
        if (refusal) {
            if (out_err) {
                *out_err = strdup(refusal.UTF8String);
            }
            return 0;
        }
        void (^begin)(void) = ^{
            dispatch_async(voice_queue(), ^{
                start_capture(engine, session);
            });
        };
        void (^refuse)(NSString *) = ^(NSString *msg) {
            dispatch_async(voice_queue(), ^{
                gStarting = NO;
                if (session == gSession) {
                    emit_error(engine, session, msg);
                }
            });
        };
        [AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio completionHandler:^(BOOL granted) {
            if (!granted) {
                refuse(@"Microphone access is off for Access Layer. Turn it on in System Settings > Privacy & Security > Microphone.");
                return;
            }
            if (!is_apple(engine)) {
                begin();
                return;
            }
            [SFSpeechRecognizer requestAuthorization:^(SFSpeechRecognizerAuthorizationStatus st) {
                if (st != SFSpeechRecognizerAuthorizationStatusAuthorized) {
                    refuse(@"Speech recognition is off for Access Layer. Turn it on in System Settings > Privacy & Security > Speech Recognition.");
                    return;
                }
                begin();
            }];
        }];
        return 1;
    }
}

static void stop_on_queue(void) {
    if (!gListening) {
        return;
    }
    NSString *engine = gEngineID;
    uint64_t session = gSession;
    gStopTime = CFAbsoluteTimeGetCurrent();
#ifdef AL_NEWAPI
    if (is_apple_new(engine)) {
        // The Swift side reports "transcribing", the final text and "idle".
        gListening = NO;
        al_newapi_stop();
        return;
    }
#endif
    // Stop feeding audio; the final result arrives through the task's result handler.
    [gEngine.inputNode removeTapOnBus:0];
    [gEngine stop];
    gListening = NO;
    [gAppleRequest endAudio];
    emit_state(engine, session, @"transcribing");
    dispatch_after(dispatch_time(DISPATCH_TIME_NOW, (int64_t)(10 * NSEC_PER_SEC)), voice_queue(), ^{
        if (session == gSession && !gFinalSent) {
            gFinalSent = YES;
            [gAppleTask cancel];
            teardown_apple();
            emit_error(engine, session, @"Speech recognition did not finish.");
        }
    });
}

void al_voice_stop(void) {
    dispatch_async(voice_queue(), ^{
        stop_on_queue();
    });
}

void al_voice_cancel(void) {
    dispatch_async(voice_queue(), ^{
        NSString *engine = gEngineID;
        uint64_t session = gSession;
        // A new session number makes every pending callback of this one a no-op.
        gSession++;
        gStarting = NO;
        gFinalSent = YES;
#ifdef AL_NEWAPI
        if (engine && is_apple_new(engine)) {
            al_newapi_cancel();
        }
#endif
        [gAppleTask cancel];
        teardown_capture();
        teardown_apple();
        if (engine) {
            emit_state(engine, session, @"idle");
        }
    });
}

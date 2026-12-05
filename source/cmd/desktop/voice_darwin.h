#ifndef AL_VOICE_DARWIN_H
#define AL_VOICE_DARWIN_H

#include <stddef.h>

// Voice input (DA-58). Audio never leaves this Mac: the Apple engines set
// requiresOnDeviceRecognition, and the new API engine uses Apple's on-device model.
// Events go to Go through alGoVoiceEvent as JSON.

// al_voice_engines_json returns a malloc'd JSON array of engine descriptions.
int al_voice_engines_json(char **out_json, size_t *out_len);
// al_voice_start checks the engine and asks for permissions; capture starts asynchronously.
// It returns 0 and a malloc'd message in out_err when the engine cannot start.
int al_voice_start(const char *engine, char **out_err);
void al_voice_stop(void);
void al_voice_cancel(void);

#endif

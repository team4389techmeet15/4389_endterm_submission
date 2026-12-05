// The C interface of mobile/native: the included Tor, Helios and privacy detector of the
// mobile app. The Go core (cmd/mobile/*_ios.go) is its only caller.
#ifndef AL_NATIVE_H
#define AL_NATIVE_H

#include <stdint.h>

// States that al_arti_status returns.
#define AL_ARTI_OFF 0
#define AL_ARTI_STARTING 1
#define AL_ARTI_READY 2
#define AL_ARTI_FAILED 3

// al_arti_start starts Tor with its state and cache folders and opens a SOCKS5 port on
// 127.0.0.1 with a port the system picks. It returns at once; Tor connects in the
// background. 0 means started, -1 bad folders, -2 already running, -3 failed to start.
int32_t al_arti_start(const char *state_dir, const char *cache_dir);

// al_arti_status writes the SOCKS5 port (0 before it listens) and the connection progress
// in percent, and returns one of the AL_ARTI states.
int32_t al_arti_status(uint16_t *port, uint8_t *percent);

// al_arti_stop closes the SOCKS5 port and every Tor connection.
void al_arti_stop(void);

// Helios states that al_helios_status returns.
#define AL_HELIOS_OFF 0
#define AL_HELIOS_STARTING 1
#define AL_HELIOS_READY 2
#define AL_HELIOS_FAILED 3

// al_helios_start starts Helios for Sepolia with its data folder, its execution and consensus
// servers (the app's loopback relay sessions) and, when Helios has no cached checkpoint, the
// checkpoint the app checked as 0x and 64 hex digits, or empty. It serves Ethereum JSON-RPC on
// 127.0.0.1 with a port the system picks. It returns at once. 0 means started, -1 bad
// arguments, -2 already running, -3 failed to start.
int32_t al_helios_start(const char *data_dir, const char *execution_rpc, const char *consensus_rpc, const char *checkpoint);

// al_helios_status writes the RPC port (0 until Helios is in sync) and returns one of the
// AL_HELIOS states. Helios is ready only while it answers eth_blockNumber, as on desktop.
int32_t al_helios_status(uint16_t *port);

// al_helios_stop stops Helios.
void al_helios_stop(void);

// Detector states that al_detector_status returns.
#define AL_DETECTOR_OFF 0
#define AL_DETECTOR_STARTING 1
#define AL_DETECTOR_READY 2
#define AL_DETECTOR_FAILED 3

// al_detector_start starts the privacy detector with the folder of its exported model
// (detector-backbone.gguf, detector-head.safetensors, detector-meta.json) and the session key
// as 64 hex digits. It answers the desktop helper's protocol on 127.0.0.1 with a port the
// system picks, and loads the model in the background. 0 means started, -1 bad arguments,
// -2 already running, -3 failed to start.
int32_t al_detector_start(const char *model_dir, const char *key_hex);

// al_detector_status writes the port (0 until the model is loaded) and returns one of the
// AL_DETECTOR states.
int32_t al_detector_status(uint16_t *port);

// al_detector_stop stops the detector and frees the model.
void al_detector_stop(void);

#endif

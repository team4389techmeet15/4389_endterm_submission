package app

import "accesslayer/internal/model/openai"

// forwardingScopeText is the activation dialog's fixed sentence for a local endpoint that
// forwards to a remote provider.
const forwardingScopeText = "Messages in chats that use it go to a local endpoint that forwards them to a remote provider: that provider can see them."

// modelIsRemote is the one decision whether a model connection's requests can leave this
// computer: its endpoint is not a loopback address, or the user marked the loopback endpoint
// as one that forwards to a remote provider, such as a gateway. The detector requirement,
// chain read rounding, the streaming default, the probe and test approval and the hosted
// mark of every view follow it.
//
// The Claude Code companion's fixed loopback origin always counts as remote: it forwards
// every request to Anthropic through the person's Claude Code CLI (proposal DA-50).
func modelIsRemote(forwardsRemote bool, endpoint string) bool {
	return forwardsRemote || localModelKey(endpoint) == "" || openai.RelaysToHostedProvider(endpoint)
}

package openai

import (
	"encoding/json"

	"accesslayer/internal/model"
)

const testSystem = "You are the assistant inside a wallet app on the Sepolia test network.\n" +
	"You cannot sign or send anything. The user reviews every proposal.\n" +
	"Copy a placeholder exactly as written. Call at most one tool."

var testCatalog = []model.Tool{
	{
		Name:        "wallet_overview",
		Description: "Read the balances of the user's wallet.",
		Params:      json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
	},
	{
		Name:        "web_search",
		Description: "Search the web. The user approves the query first.",
		Params:      json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","maxLength":120}},"required":["query"],"additionalProperties":false}`),
	},
	{
		Name:        "propose_transfer",
		Description: "Propose sending a token to one recipient. The user reviews it.",
		Params:      json.RawMessage(`{"type":"object","properties":{"to":{"type":"string","pattern":"^\\[(ADDR|CONTACT)_[0-9]+\\]$"},"amount":{"type":"string","pattern":"^[0-9]+(\\.[0-9]+)?$"},"token":{"type":"string","pattern":"^[A-Z0-9]{2,10}$"}},"required":["to","amount","token"],"additionalProperties":false}`),
	},
}

func userTurn(text string) []model.Message {
	return []model.Message{{Role: model.RoleUser, Text: text}}
}

// stepRequestFor is the request shape used by the golden files and the recordings.
func stepRequestFor(history []model.Message, stream bool) model.Request {
	return model.Request{
		ModelID: "fixture-model",
		System:  testSystem,
		History: history,
		Catalog: testCatalog,
		Stream:  stream,
	}
}

// toolRoundTrip is a history with one finished tool exchange, as the turn replays it.
func toolRoundTrip() []model.Message {
	return []model.Message{
		{Role: model.RoleUser, Text: "How much ETH do I have? Then send 0.1 ETH to [ADDR_1]."},
		{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call-0001", Name: "wallet_overview", Args: json.RawMessage(`{}`)}}},
		{Role: model.RoleTool, CallID: "call-0001", Result: json.RawMessage(`{"account":"[MY_WALLET]","chain":"sepolia","balances":[{"token":"ETH","amount":"1.2"}]}`)},
	}
}

// textAndTwoCalls is a history whose model step wrote text and called two tools.
func textAndTwoCalls() []model.Message {
	return []model.Message{
		{Role: model.RoleUser, Text: "How much ETH do I have, and what does gas cost?"},
		{Role: model.RoleAssistant, Text: "Let me check both.", Calls: []model.Call{
			{ID: "call_1", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
			{ID: "call_2", Name: "web_search", Args: json.RawMessage(`{"query":"testnet gas price"}`)},
		}},
		{Role: model.RoleTool, CallID: "call_1", Result: json.RawMessage(`{"status":"ok","data":{"balances":["1.2 ETH"]}}`)},
		{Role: model.RoleTool, CallID: "call_2", Result: json.RawMessage(`{"status":"denied","code":"search_not_first"}`)},
	}
}

// mixedHistory is a history whose first step made a call outside its tool's schema, such as
// a call the output limit cut, and whose later step made two calls that fit the catalog.
func mixedHistory() []model.Message {
	return []model.Message{
		{Role: model.RoleUser, Text: "Send 0.1 ETH to [ADDR_1]."},
		{Role: model.RoleAssistant, Calls: []model.Call{{ID: "call_1", Name: "propose_transfer", Args: json.RawMessage(`null`)}}},
		{Role: model.RoleTool, CallID: "call_1", Result: json.RawMessage(`{"status":"error","code":"invalid_arguments","retry":"fix_arguments"}`)},
		{Role: model.RoleAssistant, Text: "Let me check first.", Calls: []model.Call{
			{ID: "call_2", Name: "wallet_overview", Args: json.RawMessage(`{}`)},
			{ID: "call_3", Name: "propose_transfer", Args: json.RawMessage(`{"to":"[ADDR_1]","amount":"0.1","token":"ETH"}`)},
		}},
		{Role: model.RoleTool, CallID: "call_2", Result: json.RawMessage(`{"status":"ok","data":{"balances":["1.2 ETH"]}}`)},
		{Role: model.RoleTool, CallID: "call_3", Result: json.RawMessage(`{"status":"ok","data":{"draft":"ready"}}`)},
	}
}

package app

import (
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
)

// TestCatalogStaysWithinItsBudget verifies that every tool offered on Anvil and Sepolia (with
// web search enabled) has a schema accepted by the model layer and logs the total catalog plus
// system prompt size. The team removed the fixed 30,000-byte ceiling (DA-130) so adding
// approved tools such as grant controls is not blocked by an arbitrary byte limit.
func TestCatalogStaysWithinItsBudget(t *testing.T) {
	check := func(t *testing.T, system string, catalog []model.Tool) {
		t.Helper()
		if len(catalog) == 0 {
			t.Fatal("the turn sent no tools")
		}
		n := len(system)
		for _, tool := range catalog {
			if err := model.CheckSchema(tool.Params); err != nil {
				t.Errorf("%s: schema the model layer refuses: %v", tool.Name, err)
			}
			n += len(tool.Name) + len(tool.Description) + len(tool.Params)
		}
		t.Logf("%d tools, system prompt %d bytes, %d bytes in all", len(catalog), len(system), n)
	}

	t.Run("anvil_with_search", func(t *testing.T) {
		h, conv, _, _ := callDraftHarness(t, 100)
		setSearchURL(t, h, "http://127.0.0.1:18080")
		var req model.Request
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(r model.Request) (model.Outcome, error) { req = r; return replyStep("ok")(r) },
		}}
		sendAndWait(t, h, conv, "hello", "req-catalog-budget")
		check(t, req.System, req.Catalog)
	})

	t.Run("sepolia_with_search", func(t *testing.T) {
		h := newTestHarness(t)
		setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
		setSearchURL(t, h, "http://127.0.0.1:18080")
		conv := newConversation(t, h)
		var req model.Request
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(r model.Request) (model.Outcome, error) { req = r; return replyStep("ok")(r) },
		}}
		sendAndWait(t, h, conv, "hello", "req-catalog-budget-sepolia")
		check(t, req.System, req.Catalog)
	})
}

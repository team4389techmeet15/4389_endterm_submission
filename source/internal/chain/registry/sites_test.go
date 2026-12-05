package registry

import (
	"strings"
	"testing"
)

func TestEmbeddedSitesParse(t *testing.T) {
	list, err := Sites()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 1000 {
		t.Fatalf("%d sites, want at least 1000", len(list))
	}
	lido := FindSites(list, "Lido", 8)
	if len(lido) == 0 || lido[0].Slug != "lido" || lido[0].URL.String() != "https://lido.fi/" {
		t.Fatalf("Lido = %+v", lido)
	}
}

func TestFindSitesMatchesWholeWords(t *testing.T) {
	list, err := parseSites([]byte(`{"source":"s","recorded_at":"2026-11-29","protocols":[
		{"slug":"fluid-dex","name":"Fluid DEX","category":"Dexs","site":"https://fluid.io/","github":[]},
		{"slug":"fluid-lending","name":"Fluid Lending","category":"Lending","site":"https://fluid.io/","github":[]},
		{"slug":"fluidtokens","name":"FluidTokens","category":"Lending","site":"https://app.fluidtokens.com/","github":["FluidTokens"]},
		{"slug":"fluid","name":"Fluid","category":"Lending","site":"https://fluid.io/","github":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range FindSites(list, " FLUID ", 8) {
		got = append(got, s.Slug)
	}
	if strings.Join(got, ",") != "fluid,fluid-dex,fluid-lending" {
		t.Fatalf("fluid = %v", got)
	}
	if len(FindSites(list, "fluid", 2)) != 2 || FindSites(list, "--", 8) != nil {
		t.Fatal("limit or empty name not honored")
	}
}

func TestSitesRefuseBadEntries(t *testing.T) {
	for name, site := range map[string]string{
		"http":     `"http://fluid.io/"`,
		"path":     `"https://fluid.io/app"`,
		"port":     `"https://fluid.io:8443/"`,
		"userinfo": `"https://a@fluid.io/"`,
		"no dot":   `"https://localhost/"`,
	} {
		_, err := parseSites([]byte(`{"source":"s","recorded_at":"d","protocols":[{"slug":"x","name":"X","category":"","site":` + site + `,"github":[]}]}`))
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, doc := range map[string]string{
		"repeated slug": `{"source":"s","recorded_at":"d","protocols":[{"slug":"x","name":"X","category":"","site":"https://x.io/","github":[]},{"slug":"x","name":"Y","category":"","site":"https://y.io/","github":[]}]}`,
		"unknown field": `{"source":"s","recorded_at":"d","protocols":[{"slug":"x","name":"X","category":"","site":"https://x.io/","github":[],"tvl":1}]}`,
		"bad org":       `{"source":"s","recorded_at":"d","protocols":[{"slug":"x","name":"X","category":"","site":"https://x.io/","github":["a/b"]}]}`,
		"empty":         `{"source":"s","recorded_at":"d","protocols":[]}`,
	} {
		if _, err := parseSites([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

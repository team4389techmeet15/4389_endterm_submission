//go:build !smoke

package archtest

var repoBuildTagSets = []buildTagSet{
	{name: "default", flags: nil},
	{name: "purego", flags: []string{"-tags=purego"}},
	{name: "smoke", flags: []string{"-tags=smoke"}},
	// Dev mode (cmd/desktop/mode_dev.go, assets_smoke.go) builds only under this tag (TOB-37). The gate tag is left out: the
	// native gate (cmd/desktop/gate_darwin.go) opens test listeners on purpose to prove the
	// sandbox blocks egress, and it never ships.
	{name: "dev", flags: []string{"-tags=dev"}},
	// The macOS release adds speechanalyzer when it links the new speech library
	// (scripts/build-macos-app.sh). The devserver tag is left out for the same reason as gate:
	// the browser dev bridge (cmd/desktop/devserver.go) opens a loopback HTTP server on purpose
	// and never ships, and that server is its only violation.
	{name: "purego,speechanalyzer", flags: []string{"-tags=purego,speechanalyzer"}},
}

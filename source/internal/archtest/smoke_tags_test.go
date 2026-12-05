//go:build smoke

package archtest

var repoBuildTagSets = []buildTagSet{
	{name: "smoke", flags: []string{"-tags=smoke"}},
	{name: "purego,smoke", flags: []string{"-tags=purego,smoke"}},
}

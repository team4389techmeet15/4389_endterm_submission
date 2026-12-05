package urlgate

import _ "embed"

//go:embed data/safe.json
var embeddedBrands []byte

//go:embed data/confusables.txt
var embeddedConfusables []byte

//go:embed data/public_suffix_list.dat
var embeddedSuffixList []byte

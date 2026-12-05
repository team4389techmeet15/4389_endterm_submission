// Package cards validates synthetic card activity for sample card profiles.
package cards

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Provider is a sample card provider. The names are invented: the app has no issuer
// connection, and its card data is synthetic.
type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

var providers = []Provider{
	{"sample_a", "Sample Card A"},
	{"sample_b", "Sample Card B"},
	{"sample_c", "Sample Card C"},
}

func Providers() []Provider { return slices.Clone(providers) }

func FindProvider(id string) (Provider, bool) {
	for _, p := range providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

type Activity struct {
	ID       string `json:"id"`
	Date     string `json:"date"`
	Kind     string `json:"kind"`
	Currency string `json:"currency"`
	Minor    int64  `json:"minor"`
}

type Statement struct {
	Digest string     `json:"digest"`
	From   string     `json:"from"`
	To     string     `json:"to"`
	Rows   []Activity `json:"rows"`
}

const Header = "sample_id,date,kind,currency,amount"

// Sample is the bundled synthetic statement dated date (YYYY-MM-DD): the rows that the
// Cards view loads with "Load sample CSV".
func Sample(date string) string {
	return strings.Join([]string{Header,
		"sample-1," + date + ",purchase,USD,25.50",
		"sample-2," + date + ",refund,USD,5.25",
		"sample-3," + date + ",hold,USD,8.00",
		"sample-4," + date + ",decline,USD,7.00",
		"sample-5," + date + ",purchase,EUR,12.30",
	}, "\n")
}

const MaxCSVBytes = 128 << 10

var sampleID = regexp.MustCompile(`^sample-[1-9][0-9]{0,5}$`)
var money = regexp.MustCompile(`^(0|[1-9][0-9]{0,7})(\.[0-9]{1,2})?$`)
var nickname = regexp.MustCompile(`^[A-Za-z][A-Za-z -]{0,29}$`)

func ValidNickname(name string) bool {
	lower := strings.ToLower(name)
	return nickname.MatchString(name) && !strings.Contains(lower, "password") && !strings.Contains(lower, "secret") && !strings.Contains(lower, "seed phrase")
}

func ParseMinor(value string) (int64, bool) {
	if !money.MatchString(value) {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(value, ".")
	minor, err := strconv.ParseInt(whole+(fraction + "00")[:2], 10, 64)
	return minor, err == nil
}

func Parse(raw string) (Statement, error) {
	if len(raw) > MaxCSVBytes {
		return Statement{}, fmt.Errorf("sample CSV is too large")
	}
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\ufeff")))
	reader.FieldsPerRecord = 5
	header, err := reader.Read()
	if err != nil || !slices.Equal(header, strings.Split(Header, ",")) {
		return Statement{}, fmt.Errorf("use the sample CSV format and omit all card credentials and personal data")
	}
	var result Statement
	seen := map[string]bool{}
	for {
		fields, err := reader.Read()
		if err == io.EOF {
			break
		}
		n := len(result.Rows) + 2
		if err != nil || !sampleID.MatchString(fields[0]) || seen[fields[0]] {
			return Statement{}, fmt.Errorf("invalid or repeated sample ID at row %d", n)
		}
		seen[fields[0]] = true
		date := fields[1]
		if _, err := time.Parse(time.DateOnly, date); err != nil || len(date) != len(time.DateOnly) {
			return Statement{}, fmt.Errorf("invalid date at row %d", n)
		}
		switch fields[2] {
		case "purchase", "refund", "hold", "decline", "reversal":
		default:
			return Statement{}, fmt.Errorf("unsupported activity kind at row %d", n)
		}
		switch fields[3] {
		case "USD", "EUR", "GBP", "CAD", "AUD", "CHF", "SGD", "HKD", "AED", "INR":
		default:
			return Statement{}, fmt.Errorf("unsupported two-decimal currency at row %d", n)
		}
		minor, ok := ParseMinor(fields[4])
		if !ok {
			return Statement{}, fmt.Errorf("invalid amount at row %d", n)
		}
		if minor == 0 {
			return Statement{}, fmt.Errorf("amount must be positive at row %d", n)
		}
		result.Rows = append(result.Rows, Activity{fields[0], date, fields[2], fields[3], minor})
		if result.From == "" || date < result.From {
			result.From = date
		}
		if date > result.To {
			result.To = date
		}
	}
	if len(result.Rows) == 0 {
		return Statement{}, fmt.Errorf("add at least one sample activity row")
	}
	digest := sha256.Sum256([]byte(raw))
	result.Digest = hex.EncodeToString(digest[:])
	return result, nil
}

type Total struct {
	Currency  string `json:"currency"`
	Purchases int64  `json:"purchases"`
	Refunds   int64  `json:"refunds"`
	Holds     int64  `json:"holds"`
}

func Totals(rows []Activity) []Total {
	byCurrency := map[string]Total{}
	for _, row := range rows {
		total := byCurrency[row.Currency]
		total.Currency = row.Currency
		switch row.Kind {
		case "purchase":
			total.Purchases += row.Minor
		case "refund":
			total.Refunds += row.Minor
		case "hold":
			total.Holds += row.Minor
		default:
			continue
		}
		byCurrency[row.Currency] = total
	}
	out := []Total{}
	for _, total := range byCurrency {
		out = append(out, total)
	}
	slices.SortFunc(out, func(a, b Total) int { return strings.Compare(a.Currency, b.Currency) })
	return out
}

func Format(minor int64) string {
	if minor < 0 {
		return "-" + Format(-minor)
	}
	return fmt.Sprintf("%d.%02d", minor/100, minor%100)
}

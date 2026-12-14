package ussd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// LoanDisclosure is the pre-acceptance disclosure exactly as the borrower saw
// it, with the figures it states.
type LoanDisclosure struct {
	Text              string
	Template          string
	Language          string
	MaxRepaymentLocal int64
	DueDate           time.Time
}

// loanDisclosureKey holds the last disclosure shown in the session.
const loanDisclosureKey = "loan_disclosure"

var disclosureKeys = []string{"loan_terms_rate", "loan_terms_late", "loan_terms_accept"}

// NewLoanDisclosure renders the disclosure: the maximum APR, the most the
// borrower repays by the due date at that rate, and the late-payment tiers.
// The maximum assumes the rate stays at the cap for the whole term,
// compounded continuously, so the real figure is never higher.
func NewLoanDisclosure(lang, currency string, amount float64, durationDays int, now time.Time, t LoanTerms) LoanDisclosure {
	maxRepay := math.Ceil(amount * math.Exp(float64(t.MaxAPRBps)/10_000*float64(durationDays)/365))
	due := now.AddDate(0, 0, durationDays)
	body := Format(lang, "loan_terms_rate", pct(t.MaxAPRBps), currency, maxRepay, due.Format("02/01"))
	if late := lateLine(lang, t); late != "" {
		body += "\n" + late
	}
	return LoanDisclosure{
		Text:              body + "\n" + GetLocalizedMessage(lang, "loan_terms_accept"),
		Template:          DisclosureTemplate(lang),
		Language:          lang,
		MaxRepaymentLocal: int64(maxRepay) * 100,
		DueDate:           time.Date(due.Year(), due.Month(), due.Day(), 0, 0, 0, 0, time.UTC),
	}
}

// LoanTermsText renders the disclosure text alone.
func LoanTermsText(lang, currency string, amount float64, durationDays int, now time.Time, t LoanTerms) string {
	return NewLoanDisclosure(lang, currency, amount, durationDays, now, t).Text
}

// DisclosureTemplate identifies the disclosure wording in one language: the
// template keys plus a digest of their text, so any wording change yields a
// new identifier.
func DisclosureTemplate(lang string) string {
	h := sha256.New()
	for _, k := range disclosureKeys {
		h.Write([]byte(GetLocalizedMessage(lang, k)))
		h.Write([]byte{0})
	}
	return "loan_terms/" + lang + "/" + hex.EncodeToString(h.Sum(nil))[:12]
}

func lateLine(lang string, t LoanTerms) string {
	n := len(t.PenaltyTierDays)
	if n < 2 || (t.LateFeeBps <= 0 && t.DefaultPenaltyBps <= 0) {
		return ""
	}
	days := make([]string, n-1)
	for i, d := range t.PenaltyTierDays[:n-1] {
		days[i] = strconv.Itoa(int(d))
	}
	return Format(lang, "loan_terms_late", pct(t.LateFeeBps), strings.Join(days, ", "),
		pct(t.DefaultPenaltyBps), int(t.PenaltyTierDays[n-1]))
}

// pct renders basis points as a percentage without trailing zeros.
func pct(bps int32) string {
	return strconv.FormatFloat(float64(bps)/100, 'f', -1, 64)
}

func setDisclosure(session *Session, d LoanDisclosure) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("ussd: encode loan disclosure: %w", err)
	}
	session.Data[loanDisclosureKey] = string(raw)
	return nil
}

// disclosureFrom returns the disclosure the borrower accepted, or nil when
// none was shown.
func disclosureFrom(session *Session) (*LoanDisclosure, error) {
	raw, _ := session.Data[loanDisclosureKey].(string)
	if raw == "" {
		return nil, nil //nolint:nilnil // no terms screen was shown
	}
	var d LoanDisclosure
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, fmt.Errorf("ussd: decode loan disclosure: %w", err)
	}
	return &d, nil
}

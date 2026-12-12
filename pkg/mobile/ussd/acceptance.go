package ussd

import (
	"github.com/Shamba-Records-Limited/microvault/pkg/recordpin/loanrecord"
)

// AcceptanceFor builds the acceptance record for a loan request once its loan
// reference exists. It reports false when no terms screen was shown, since
// there is then nothing the borrower accepted to record. It reads only the
// disclosure and the loan figures, never the borrower's personal data.
func AcceptanceFor(req *LoanRequest, loanReference string) (loanrecord.Acceptance, bool) {
	if req == nil || req.Disclosure == nil {
		return loanrecord.Acceptance{}, false
	}
	d := req.Disclosure
	return loanrecord.NewAcceptance(loanReference, loanrecord.AcceptanceTerms{
		DisclosureText:    d.Text,
		Template:          d.Template,
		Language:          d.Language,
		PrincipalLocal:    req.LocalAmount,
		Currency:          req.LocalCurrency,
		DurationDays:      req.DurationDays,
		MaxRepaymentLocal: d.MaxRepaymentLocal,
		DueDate:           d.DueDate,
		AcceptedAt:        req.AcceptedAt,
	}), true
}

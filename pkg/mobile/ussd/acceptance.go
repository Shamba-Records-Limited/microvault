package ussd

import (
	"github.com/Shamba-Records-Limited/microvault/pkg/attest"
)

// AcceptanceFor builds the acceptance record for a loan request once its loan
// reference exists. It reports false when no terms screen was shown, since
// there is then nothing the borrower accepted to record. It reads only the
// disclosure and the loan figures, never the borrower's personal data.
func AcceptanceFor(req *LoanRequest, loanReference string) (attest.Acceptance, bool) {
	if req == nil || req.Disclosure == nil {
		return attest.Acceptance{}, false
	}
	d := req.Disclosure
	return attest.NewAcceptance(loanReference, d.Text, d.Template, d.Language,
		req.LocalAmount, req.LocalCurrency, req.DurationDays, d.MaxRepaymentLocal,
		d.DueDate, req.AcceptedAt), true
}

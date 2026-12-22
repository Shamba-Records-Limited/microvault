package ussd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Shamba-Records-Limited/microvault/pkg/alerts"
	"github.com/Shamba-Records-Limited/microvault/pkg/background"
	"github.com/Shamba-Records-Limited/microvault/pkg/logging"

	"github.com/Shamba-Records-Limited/microvault/pkg/contracts"
	"github.com/Shamba-Records-Limited/microvault/pkg/notifications"
	"github.com/Shamba-Records-Limited/microvault/pkg/payment/moneygram"
	"github.com/Shamba-Records-Limited/microvault/pkg/phone"
	"github.com/Shamba-Records-Limited/microvault/pkg/pilot"
	pinPkg "github.com/Shamba-Records-Limited/microvault/pkg/pin"

	"github.com/samber/oops"

	pkgErrors "github.com/Shamba-Records-Limited/microvault/pkg/errors"
)

// dialStringMismatchSubject is the ops alert raised when the gateway's
// service code differs from the configured dial string.
const dialStringMismatchSubject = "USSD dial string mismatch"

// checkDialString alerts once per observed service code that differs from the
// configured dial string, since SMS copy would then send borrowers to a code
// that does not reach this deployment.
func (h *USSDHandler) checkDialString(ctx context.Context, serviceCode string) {
	observed := strings.TrimSpace(serviceCode)
	if h.dialString == "" || observed == "" || observed == h.dialString {
		return
	}
	if _, seen := h.dialMismatchSeen.LoadOrStore(observed, struct{}{}); seen {
		return
	}
	alerts.Raise(ctx, h.alerts, nil, dialStringMismatchSubject,
		fmt.Sprintf("USSD session arrived on %s but USSD_DIAL_STRING is %s; SMS copy tells borrowers to dial the configured code.", observed, h.dialString))
}

// ussdErr starts an error builder for USSD work.
func ussdErr(op string, session *Session) oops.OopsErrorBuilder {
	b := oops.In(pkgErrors.DomainUSSD).Tags("ussd").With(pkgErrors.AttrOperation, op)
	if session != nil {
		b = b.With("session_id", session.SessionID).
			With(pkgErrors.AttrUserID, session.UserID).
			With("menu", session.CurrentMenu)
	}
	return b
}

// sessionSaveErr is the one failure every handler shares. The menu the session
// was on is the attribute that matters — it says where the flow broke.
func sessionSaveErr(session *Session, cause error) error {
	return ussdErr("save_session", session).
		Code(pkgErrors.CodeStateWriteFailed).
		Wrapf(cause, "could not persist the USSD session")
}

// menus lists all menus including menus where user input contains PII (PINs, national IDs, names, birth dates, addresses).
var menus = map[string]bool{
	"register":                 true, // full name
	"register_national_id":     true, // national ID
	"bio_edit":                 true, // SEP-9 detail value (birth date, address, city, postal code)
	"pin_create":               true,
	"pin_confirm":              true,
	"loan_confirm":             true, // PIN — the loan terms and the PIN gate share one screen
	"pin_change_old":           true,
	"pin_change_new":           true,
	"pin_change_confirm":       true,
	"pin_recovery_national_id": true,
	"pin_recovery_q1":          true, // security answer
	"pin_recovery_q2":          true, // security answer
	"recover_sim_q1":           true, // security answer (new-SIM recovery)
	"recover_sim_q2":           true, // security answer (new-SIM recovery)
	"pin_recovery_new":         true,
	"pin_recovery_confirm":     true,
}

// toInt extracts an int from a session data value. JSON (Redis) round-trips
// decode numbers as float64, so this handles both int and float64.
func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	default:
		return 0
	}
}

// toInt64 extracts an int64 from a session data value, handling the same
// JSON float64 round-trip issue as toInt.
func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	case int:
		return int64(n)
	default:
		return 0
	}
}

// safeInput returns the input for logging, redacted if the current menu handles sensitive data.
func safeInput(menu, input string) string {
	if menus[menu] {
		return "[REDACTED]"
	}
	return fmt.Sprintf("%q", input)
}

// HandlerDeps are the collaborators and settings a USSDHandler needs.
// SessionManager and MenuRegistry are required; the services may be nil, in
// which case the flows that need them degrade to an error screen.
type HandlerDeps struct {
	SessionManager  *SessionManager
	MenuRegistry    *MenuRegistry
	UserService     UserService
	LoanService     LoanService
	RateService     RateService
	PINService      PINService
	AccountNotifier contracts.AccountNotifier
	LoanNotifier    contracts.LoanNotifier

	// RepayPaybill is the mobile-money paybill number shown on the repay
	// screens — the configured M-Pesa collection shortcode. Blank hides the
	// paybill line; mobile money is still offered when a prompt rail is.
	RepayPaybill string

	// MpesaPrompter enables the STK prompt rail when the loan service
	// satisfies RepaymentPrompter.
	MpesaPrompter bool

	// PromptFee estimates the fee a prompt rail's collector adds, shown in the
	// repay menu before the borrower picks it. Nil shows no fee.
	PromptFee PromptFeeEstimate

	// AirtelPrompter enables the Airtel Money prompt rail when the loan
	// service satisfies CarrierRepaymentPrompter. Separate from
	// MpesaPrompter because the rails are enabled by separate integrations
	// and either can be live without the other.
	AirtelPrompter bool

	// DialString is the configured USSD_DIAL_STRING that SMS copy tells
	// borrowers to dial. A session arriving on a different service code
	// raises an ops alert once per observed code. Blank disables the check.
	DialString string

	// Alerts receives the dial-string mismatch alert.
	Alerts alerts.Service

	// PilotGate restricts registration and access to approved pilot users.
	// nil leaves both open.
	PilotGate pilot.Gate

	// DisableMobileMoneyBorrow drops mobile money as a loan payout rail, so
	// new loans go straight to cash pickup.
	DisableMobileMoneyBorrow bool

	// AskCreditConsent adds a screen after the national ID asking whether the
	// user agrees to share their details with the credit partner.
	AskCreditConsent bool
}

// NewUSSDHandler builds the handler.
func NewUSSDHandler(deps HandlerDeps) *USSDHandler {
	accountNotifier := deps.AccountNotifier
	if accountNotifier == nil {
		accountNotifier = &notifications.NoOpAccountNotifier{}
	}
	loanNotifier := deps.LoanNotifier
	if loanNotifier == nil {
		loanNotifier = &notifications.NoOpLoanNotifier{}
	}
	h := &USSDHandler{
		sessionManager:  deps.SessionManager,
		menuRegistry:    deps.MenuRegistry,
		userService:     deps.UserService,
		loanService:     deps.LoanService,
		rateService:     deps.RateService,
		pinService:      deps.PINService,
		accountNotifier: accountNotifier,
		loanNotifier:    loanNotifier,
		repayPaybill:    deps.RepayPaybill,
		mpesaPromptOn:   deps.MpesaPrompter,
		airtelPromptOn:  deps.AirtelPrompter,
		promptFee:       deps.PromptFee,
		dialString:      strings.TrimSpace(deps.DialString),
		alerts:          deps.Alerts,

		pilotGate:            deps.PilotGate,
		mobileMoneyBorrowOff: deps.DisableMobileMoneyBorrow,
		askCreditConsent:     deps.AskCreditConsent,
	}
	if deps.MpesaPrompter {
		h.mpesaPrompter, _ = deps.LoanService.(RepaymentPrompter)
	}
	if deps.AirtelPrompter {
		h.carrierPrompter, _ = deps.LoanService.(CarrierRepaymentPrompter)
	}
	return h
}

// HandleRequest handles a USSD request
func (h *USSDHandler) HandleRequest(ctx context.Context, sessionID, phoneNumber, serviceCode, networkCode, input string) (string, error) {
	ctx = logging.With(ctx, slog.String("session_id", sessionID))

	// Get or create session
	session, err := h.sessionManager.GetOrCreateSession(ctx, sessionID, phoneNumber, serviceCode, networkCode)
	if err != nil {
		return h.formatError("en", "session_expired"), nil
	}

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("ussd.session_id", sessionID), attribute.String("ussd.menu", session.CurrentMenu))
	if session.UserID != "" {
		span.SetAttributes(attribute.String(pkgErrors.AttrUserID, session.UserID))
	}

	slog.InfoContext(ctx, "ussd session step", slog.String("service_code", serviceCode), slog.String("network_code", networkCode), slog.String("phone_number", phone.Redact(phoneNumber)), slog.String("current_menu", session.CurrentMenu), slog.String("input", safeInput(session.CurrentMenu, input)))

	// Handle empty input (first request)
	if input == "" {
		h.checkDialString(ctx, serviceCode)
		return h.handleInitialRequest(ctx, session)
	}

	// Handle input based on current menu
	return h.handleMenuInput(ctx, session, input)
}

// handleInitialRequest handles the first USSD dial
func (h *USSDHandler) handleInitialRequest(ctx context.Context, session *Session) (string, error) {
	// If no user service is configured, go directly to main menu
	if h.userService == nil {
		return h.showMainMenu(session)
	}

	// Check if user is registered
	user, _, err := h.userService.GetUserWithAccounts(ctx, session.PhoneNumber)
	if err != nil || user == nil {
		if body, stop := h.pilotPhoneGate(ctx, session); stop {
			return body, nil
		}
		// New user — choose language first, then register in that language.
		session.CurrentMenu = "language_select"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showLanguageMenu(session)
	}

	// User registered, associate with session and show main menu.
	// Always reset to main menu to prevent stale CurrentMenu from a
	// previous session with the same ID (AT retries, etc.).
	if userMap, ok := user.(map[string]any); ok {
		if id, ok := userMap["id"].(string); ok {
			session.UserID = id
		}
	}

	if body, stop := h.pilotUserGate(ctx, session); stop {
		return body, nil
	}

	// Self-heal: a registered user with no PIN can't use the account and would
	// otherwise be silently blocked at every PIN gate. The atomic-insert flow
	// makes this impossible going forward, but guard against legacy/imported or
	// manually-created rows by routing them to set a PIN.
	if h.pinService != nil && session.UserID != "" {
		if hasPIN, err := h.pinService.HasPIN(ctx, session.UserID); err == nil && !hasPIN {
			session.Data["set_pin_only"] = true
			session.CurrentMenu = "pin_create"
			if err := h.sessionManager.SaveSession(ctx, session); err != nil {
				return "", sessionSaveErr(session, err)
			}
			return h.showMenu(session, "pin_create")
		}
	}

	session.CurrentMenu = "main"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMainMenu(session)
}

// handleMenuInput handles user input for current menu
func (h *USSDHandler) handleMenuInput(ctx context.Context, session *Session, input string) (string, error) {
	input = strings.TrimSpace(input)

	// Global back/home navigation is resolved before the per-menu handlers so
	// no handler has to implement it. Menus that bind "0" themselves, or where
	// stepping back would weaken a verification gate, are excluded by
	// navBackTargets and fall through untouched.
	if resp, handled, err := h.handleNavigation(ctx, session, input); handled {
		return resp, err
	}

	switch session.CurrentMenu {
	// Core navigation
	case "main":
		return h.handleMainMenu(ctx, session, input)
	case "language_select":
		return h.handleLanguageSelect(ctx, session, input)
	case "my_account":
		return h.handleMyAccount(ctx, session, input)

	// Registration flow
	case "register":
		return h.handleRegistration(ctx, session, input)
	case "register_national_id":
		return h.handleRegistrationNationalID(ctx, session, input)
	case "register_consent":
		return h.handleRegistrationConsent(ctx, session, input)
	case "my_details":
		return h.handleMyDetails(ctx, session, input)
	case "bio_edit":
		return h.handleBioEdit(ctx, session, input)

	// New-SIM account recovery (reached from the duplicate-national-ID case)
	case "recover_offer":
		return h.handleRecoverOffer(ctx, session, input)
	case "recover_sim_q1":
		return h.handleRecoverSimQ1(ctx, session, input)
	case "recover_sim_q2":
		return h.handleRecoverSimQ2(ctx, session, input)

	// PIN creation (during registration)
	case "pin_create":
		return h.handlePINCreate(ctx, session, input)
	case "pin_confirm":
		return h.handlePINConfirm(ctx, session, input)

	// Security questions setup (during registration or PIN manager)
	case "security_q1_select":
		return h.handleSecurityQ1Select(ctx, session, input)
	case "security_q1_answer":
		return h.handleSecurityQ1Answer(ctx, session, input)
	case "security_q2_select":
		return h.handleSecurityQ2Select(ctx, session, input)
	case "security_q2_answer":
		return h.handleSecurityQ2Answer(ctx, session, input)

	// PIN verification gates

	// PIN manager
	case "pin_manager":
		return h.handlePINManager(ctx, session, input)
	case "pin_change_old":
		return h.handlePINChangeOld(ctx, session, input)
	case "pin_change_new":
		return h.handlePINChangeNew(ctx, session, input)
	case "pin_change_confirm":
		return h.handlePINChangeConfirm(ctx, session, input)

	// PIN recovery
	case "pin_recovery_national_id":
		return h.handlePINRecoveryNationalID(ctx, session, input)
	case "pin_recovery_q1":
		return h.handlePINRecoveryQ1(ctx, session, input)
	case "pin_recovery_q2":
		return h.handlePINRecoveryQ2(ctx, session, input)
	case "pin_recovery_new":
		return h.handlePINRecoveryNew(ctx, session, input)
	case "pin_recovery_confirm":
		return h.handlePINRecoveryConfirm(ctx, session, input)

	// Loan flow
	case "loan_product":
		return h.handleLoanProduct(ctx, session, input)
	case "request_loan", "loan_amount":
		return h.handleLoanAmount(ctx, session, input)
	case "payout_method":
		return h.handlePayoutMethod(ctx, session, input)
	case "loan_terms":
		return h.handleLoanTerms(ctx, session, input)
	case "loan_confirm":
		return h.handleLoanConfirm(ctx, session, input)
	case "my_loans":
		return h.handleMyLoans(ctx, session)
	case "repay_loan":
		return h.handleRepayLoan(ctx, session, input)
	case "repay_rail":
		return h.handleRepayRail(ctx, session, input)
	case "repay_mobile":
		return h.handleRepayMobile(ctx, session, input)

	default:
		return h.showMainMenu(session)
	}
}

// handleMainMenu handles main menu selection (4-option menu).
func (h *USSDHandler) handleMainMenu(ctx context.Context, session *Session, input string) (string, error) {
	switch input {
	case "1": // Request Loan
		if h.loanService != nil {
			outstanding, err := h.loanService.HasOutstandingLoan(ctx, session.UserID)
			if err != nil {
				slog.ErrorContext(ctx, "outstanding loan check failed", slog.String("user_id", session.UserID), slog.Any("error", err))
				return h.formatError(session.Language, "error"), nil
			}
			if outstanding {
				return h.formatResponse(session.Language, "END", "loan_outstanding"), nil
			}
		}
		return h.startBorrow(ctx, session)
	case "2": // Repay Loan
		// No PIN gate. Nothing leaves the borrower's wallet as a result of
		// this session — the cash rail is paid at an agent counter and the
		// paybill from their own mobile-money menu, each with its own
		// authorisation. A forgotten PIN must not become a reason not to repay.
		session.CurrentMenu = "repay_loan"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.handleRepayLoan(ctx, session, "")
	case "3": // My Loans
		session.CurrentMenu = "my_loans"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.handleMyLoans(ctx, session)
	case "4": // My Account
		session.CurrentMenu = "my_account"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showAccountMenu(ctx, session)
	default:
		mainMenu, err := h.showMainMenu(session)
		if err != nil {
			return "", err
		}
		return h.formatResponse(session.Language, "CON", "invalid_input") + "\n" + mainMenu, nil
	}
}

// handleLanguageSelect handles language selection
func (h *USSDHandler) handleLanguageSelect(ctx context.Context, session *Session, input string) (string, error) {
	var language string
	switch input {
	case "1":
		language = "en"
	case "2":
		language = "sw"
	case "3":
		language = "fr"
	case "0":
		// Back: unregistered users must still pick a language before registering.
		if session.UserID == "" {
			return h.showLanguageMenu(session)
		}
		session.CurrentMenu = "main"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMainMenu(session)
	default:
		return h.showLanguageMenu(session)
	}

	session.Language = language

	// New (unregistered) users continue into registration in the chosen
	// language; registered users return to the main menu.
	if session.UserID == "" {
		response, err := h.showRegistrationMenu(session)
		if err != nil {
			return "", err
		}
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return response, nil
	}

	session.CurrentMenu = "main"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMainMenu(session)
}

// handleRegistration handles user registration
func (h *USSDHandler) handleRegistration(ctx context.Context, session *Session, input string) (string, error) {
	slog.InfoContext(ctx, "handleRegistration called - SessionID", slog.String("session_id", session.SessionID))

	// Store name (required).
	fullName := strings.TrimSpace(input)
	if fullName == "" {
		return h.conNav(session, "reg_name_required"), nil
	}
	session.Data["full_name"] = fullName

	// Ask for national ID
	session.CurrentMenu = "register_national_id"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	slog.InfoContext(ctx, "Registration - stored full_name, updated CurrentMenu to: register_national_id")

	return h.conWithNav(session, "register_national_id", "reg_enter_national_id"), nil
}

// handleRegistrationNationalID stores the (required) national ID and advances
// straight to PIN creation. Bio and security questions are deferred to the
// account menu to keep the flow inside the
// USSD session budget. Nothing is persisted until the PIN is confirmed, so a
// dropped session leaves no half-registered account.
func (h *USSDHandler) handleRegistrationNationalID(ctx context.Context, session *Session, input string) (string, error) {
	nationalID := strings.TrimSpace(input)
	if nationalID == "" {
		return h.conNav(session, "reg_national_id_required"), nil
	}

	if body, stop, err := h.pilotIDGate(ctx, session, nationalID); stop || err != nil {
		return body, err
	}

	// Reject an already-registered national ID up front, before the user spends
	// the rest of the session on a PIN. Re-prompt (CON) so a mistyped digit can
	// be corrected. The DB unique constraint remains the real guard.
	if taken, err := h.userService.NationalIDExists(ctx, nationalID); err != nil {
		slog.ErrorContext(ctx, "handleRegistrationNationalID: national ID check failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	} else if taken {
		// Usually this is the same person on a new SIM (lost phone), so offer
		// account recovery rather than dead-ending. Ownership is verified in
		// the recovery flow before anything is rebound.
		session.Data["recover_national_id"] = nationalID
		session.CurrentMenu = "recover_offer"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.formatResponse(session.Language, "CON", "recover_offer"), nil
	}

	session.Data["national_id"] = nationalID
	delete(session.Data, creditConsentKey)

	if h.askCreditConsent {
		session.CurrentMenu = "register_consent"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.conWithNav(session, "register_consent", "reg_credit_consent"), nil
	}
	return h.continueToPIN(ctx, session)
}

// creditConsentKey holds the RFC 3339 time the user agreed to share their
// details with the credit partner.
const creditConsentKey = "credit_consent_at"

// handleRegistrationConsent records whether the user agrees to share their
// details with the credit partner. Declining still registers the account.
func (h *USSDHandler) handleRegistrationConsent(ctx context.Context, session *Session, input string) (string, error) {
	switch input {
	case "1":
		session.Data[creditConsentKey] = time.Now().UTC().Format(time.RFC3339)
	case "2":
		delete(session.Data, creditConsentKey)
	default:
		return h.conNav(session, "reg_credit_consent"), nil
	}
	return h.continueToPIN(ctx, session)
}

// continueToPIN moves registration on to PIN creation, or creates the
// account straight away when no PIN service is configured.
func (h *USSDHandler) continueToPIN(ctx context.Context, session *Session) (string, error) {
	if h.pinService == nil {
		return h.completeRegistration(ctx, session)
	}
	session.CurrentMenu = "pin_create"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.showMenu(session, "pin_create")
}

// handleRecoverOffer handles the choice presented when registration hits an
// already-registered national ID: recover the existing account onto this SIM,
// or re-enter the ID (in case of a typo).
func (h *USSDHandler) handleRecoverOffer(ctx context.Context, session *Session, input string) (string, error) {
	switch input {
	case "1": // Recover this account on this phone
		nationalID, _ := session.Data["recover_national_id"].(string)
		userID, err := h.userService.GetUserIDByNationalID(ctx, nationalID)
		if err != nil {
			slog.ErrorContext(ctx, "handleRecoverOffer: lookup by national ID failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
			return h.formatError(session.Language, "error"), nil
		}
		if userID == "" {
			// The ID was taken a moment ago but resolves to nothing now — treat
			// as a typo and let them re-enter.
			session.CurrentMenu = "register_national_id"
			if err := h.sessionManager.SaveSession(ctx, session); err != nil {
				return "", sessionSaveErr(session, err)
			}
			return h.formatResponse(session.Language, "CON", "reg_enter_national_id"), nil
		}

		if h.pinService == nil {
			return h.formatResponse(session.Language, "END", "recover_contact_support"), nil
		}
		qIDs, err := h.pinService.GetUserQuestionIDs(ctx, userID)
		if err != nil {
			slog.ErrorContext(ctx, "handleRecoverOffer: GetUserQuestionIDs failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
			return h.formatError(session.Language, "error"), nil
		}
		if len(qIDs) < 2 {
			// No knowledge factor available — cannot self-serve an account move.
			return h.formatResponse(session.Language, "END", "recover_contact_support"), nil
		}

		session.Data["recover_user_id"] = userID
		session.Data["recover_sq1_id"] = qIDs[0]
		session.Data["recover_sq2_id"] = qIDs[1]
		session.CurrentMenu = "recover_sim_q1"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return "CON " + GetLocalizedMessage(session.Language, fmt.Sprintf("sq_%d", qIDs[0])), nil

	case "2": // Re-enter the national ID
		delete(session.Data, "recover_national_id")
		session.CurrentMenu = "register_national_id"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.formatResponse(session.Language, "CON", "reg_enter_national_id"), nil

	default:
		return h.formatResponse(session.Language, "CON", "recover_offer"), nil
	}
}

// handleRecoverSimQ1 stores the first security answer and prompts for the second.
func (h *USSDHandler) handleRecoverSimQ1(ctx context.Context, session *Session, input string) (string, error) {
	if strings.TrimSpace(input) == "" {
		q1ID := toInt(session.Data["recover_sq1_id"])
		return "CON " + GetLocalizedMessage(session.Language, fmt.Sprintf("sq_%d", q1ID)), nil
	}

	session.Data["recover_sq1_answer"] = input
	session.CurrentMenu = "recover_sim_q2"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	q2ID := toInt(session.Data["recover_sq2_id"])
	return "CON " + GetLocalizedMessage(session.Language, fmt.Sprintf("sq_%d", q2ID)), nil
}

// handleRecoverSimQ2 verifies both answers and, on success, rebinds the account
// to the dialing SIM. The user must still sign in with their existing PIN — the
// rebind moves the account, it does not reset credentials.
func (h *USSDHandler) handleRecoverSimQ2(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	userID, _ := session.Data["recover_user_id"].(string)
	q1ID := toInt(session.Data["recover_sq1_id"])
	a1, _ := session.Data["recover_sq1_answer"].(string)
	q2ID := toInt(session.Data["recover_sq2_id"])

	ok, err := h.pinService.VerifySecurityAnswers(ctx, userID, []pinPkg.QuestionAnswer{
		{QuestionID: q1ID, Answer: a1},
		{QuestionID: q2ID, Answer: input},
	})
	if errors.Is(err, pinPkg.ErrAccountLocked) {
		h.clearRecoverySession(session)
		return h.formatLockedMessage(ctx, session), nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "handleRecoverSimQ2: VerifySecurityAnswers failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	if !ok {
		h.clearRecoverySession(session)
		return h.formatResponse(session.Language, "END", "recovery_answers_wrong"), nil
	}

	if err := h.userService.RebindMobileNumber(ctx, userID, session.PhoneNumber); err != nil {
		slog.ErrorContext(ctx, "handleRecoverSimQ2: rebind failed", slog.String("user_id", userID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	slog.InfoContext(ctx, "account recovered onto new SIM", slog.String("user_id", userID), slog.String("phone_number", phone.Redact(session.PhoneNumber)))

	h.clearRecoverySession(session)
	session.UserID = userID
	session.CurrentMenu = "main"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.formatResponse(session.Language, "END", "recover_success"), nil
}

// clearRecoverySession drops the transient new-SIM recovery data.
func (h *USSDHandler) clearRecoverySession(session *Session) {
	delete(session.Data, "recover_national_id")
	delete(session.Data, "recover_user_id")
	delete(session.Data, "recover_sq1_id")
	delete(session.Data, "recover_sq1_answer")
	delete(session.Data, "recover_sq2_id")
}

// bioFields is the ordered set of optional SEP-9 fields a user can maintain
// from My Details. Order fixes the picker's option numbers, so appending is
// safe but reordering renumbers the menu.
var bioFields = []struct {
	key       string // session key suffix, user-map key, and BioUpdate field
	labelKey  string // short label shown in the picker
	promptKey string // prompt shown when editing the field
}{
	{"birth_date", "label_birth_date", "bio_prompt_birth_date"},
	{"address", "label_address", "bio_prompt_address"},
	{"city", "label_city", "bio_prompt_city"},
	{"postal_code", "label_postal_code", "bio_prompt_postal_code"},
}

// bioValueBudget caps a stored value in the picker. Africa's Talking truncates
// the whole screen at 160 characters, and an address alone can exceed that, so
// long values are elided rather than allowed to push the list off the display.
const bioValueBudget = 22

// elide shortens s to at most bioValueBudget runes, marking any cut.
func elide(s string) string {
	r := []rune(s)
	if len(r) <= bioValueBudget {
		return s
	}
	return string(r[:bioValueBudget-1]) + "…"
}

// showMyDetails renders the field picker with each field's stored value, so a
// user can see what is on file before choosing what to change.
func (h *USSDHandler) showMyDetails(ctx context.Context, session *Session, notice string) (string, error) {
	userData, _, err := h.userService.GetUserWithAccounts(ctx, session.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "showMyDetails: lookup failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	values, _ := userData.(map[string]any)

	var sb strings.Builder
	if notice != "" {
		sb.WriteString(notice)
		sb.WriteString("\n")
	}
	sb.WriteString(GetLocalizedMessage(session.Language, "my_details_title"))
	unset := GetLocalizedMessage(session.Language, "my_details_not_set")
	for i, f := range bioFields {
		current, _ := values[f.key].(string)
		if current == "" {
			current = unset
		}
		fmt.Fprintf(&sb, "\n%d. %s: %s",
			i+1, GetLocalizedMessage(session.Language, f.labelKey), elide(current))
	}
	sb.WriteString("\n")
	sb.WriteString(GetLocalizedMessage(session.Language, "my_details_back"))

	return "CON " + sb.String(), nil
}

// handleMyDetails routes a picker selection to the single-field editor. "0"
// returns to the account menu; the picker binds it itself rather than relying
// on back navigation, so it is absent from navBackTargets.
func (h *USSDHandler) handleMyDetails(ctx context.Context, session *Session, input string) (string, error) {
	if input == "0" {
		session.CurrentMenu = "my_account"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showAccountMenu(ctx, session)
	}

	choice, err := strconv.Atoi(strings.TrimSpace(input))
	if err != nil || choice < 1 || choice > len(bioFields) {
		return h.showMyDetails(ctx, session, GetLocalizedMessage(session.Language, "invalid_input"))
	}

	field := bioFields[choice-1]
	session.Data["bio_field"] = field.key
	session.CurrentMenu = "bio_edit"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.conWithNav(session, "bio_edit", field.promptKey), nil
}

// handleBioEdit writes one field and returns to the picker.
func (h *USSDHandler) handleBioEdit(ctx context.Context, session *Session, input string) (string, error) {
	key, _ := session.Data["bio_field"].(string)
	if key == "" {
		session.CurrentMenu = "my_details"
		return h.showMyDetails(ctx, session, "")
	}

	value := strings.TrimSpace(input)
	if value == "" {
		return h.conWithNav(session, "bio_edit", promptKeyFor(key)), nil
	}
	if key == "birth_date" && !isISODate(value) {
		return h.conWithNav(session, "bio_edit", "bio_invalid_date"), nil
	}

	var bio BioUpdate
	switch key {
	case "birth_date":
		bio.BirthDate = value
	case "address":
		bio.Address = value
	case "city":
		bio.City = value
	case "postal_code":
		bio.PostalCode = value
	}

	if err := h.userService.UpdateBio(ctx, session.UserID, bio); err != nil {
		slog.ErrorContext(ctx, "handleBioEdit: UpdateBio: failed", slog.String("key", key), slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	delete(session.Data, "bio_field")
	session.CurrentMenu = "my_details"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.showMyDetails(ctx, session, GetLocalizedMessage(session.Language, "bio_field_saved"))
}

// promptKeyFor returns the edit prompt for a bio field key.
func promptKeyFor(key string) string {
	for _, f := range bioFields {
		if f.key == key {
			return f.promptKey
		}
	}
	return "invalid_input"
}

// completeRegistration is the final step of registration: it creates the user,
// account row, and PIN in a single atomic insert from the data collected in the
// session (name, national ID, and — when a PIN service is configured — the
// hashed PIN), fires the async on-chain account creation, sends the welcome
// SMS, and ends the session. Reaching here means every prior step succeeded, so
// no partial account is ever left behind.
func (h *USSDHandler) completeRegistration(ctx context.Context, session *Session) (string, error) {
	if h.userService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	fullName, _ := session.Data["full_name"].(string)
	nationalID, _ := session.Data["national_id"].(string)
	pinHash, _ := session.Data["pin_hash"].(string)

	if h.pilotGate != nil {
		ok, err := h.pilotGate.Matches(ctx, session.PhoneNumber, nationalID)
		if err != nil {
			slog.ErrorContext(ctx, "completeRegistration: pilot check failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
			return h.formatError(session.Language, "error"), nil
		}
		if !ok {
			return h.formatResponse(session.Language, "END", "pilot_closed"), nil
		}
	}

	regReq := &RegisterUserRequest{
		MobileNumber:      session.PhoneNumber,
		NetworkCode:       session.NetworkCode,
		FullName:          fullName,
		NationalID:        nationalID,
		PreferredLanguage: session.Language,
	}
	if pinHash != "" {
		now := time.Now()
		regReq.PinHash = pinHash
		regReq.PinSetAt = &now
	}
	if raw, _ := session.Data[creditConsentKey].(string); raw != "" {
		if at, err := time.Parse(time.RFC3339, raw); err == nil {
			regReq.CreditConsentAt = &at
		}
	}

	user, _, err := h.userService.RegisterUser(ctx, regReq)
	if err != nil {
		slog.ErrorContext(ctx, "completeRegistration: RegisterUser failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		failNote := contracts.AccountNotification{
			PhoneNumber: session.PhoneNumber,
			Reason:      "Account creation failed. Please try again.",
			Language:    session.Language,
		}
		h.notifyAsync(ctx, func(bg context.Context) error {
			return h.accountNotifier.NotifyRegistrationFailed(bg, failNote)
		})
		return h.formatError(session.Language, "error"), nil
	}

	if userMap, ok := user.(map[string]any); ok {
		if id, ok := userMap["id"].(string); ok {
			session.UserID = id
		}
	}

	// Clear transient registration data.
	delete(session.Data, "pin_hash")
	delete(session.Data, "national_id")
	delete(session.Data, creditConsentKey)

	// Welcome SMS confirming the account is active. Fired off the request path:
	// a slow SMS gateway must not delay the END screen (AT sandbox has timed out
	// at 5s, which would breach the USSD turn deadline). Phase 5 enriches this
	// with the deferred-step nudges (security questions, bio).
	welcomeNote := contracts.AccountNotification{
		PhoneNumber: session.PhoneNumber,
		FullName:    fullName,
		Language:    session.Language,
	}
	h.notifyAsync(ctx, func(bg context.Context) error {
		return h.accountNotifier.NotifyRegistrationSuccess(bg, welcomeNote)
	})

	session.CurrentMenu = "main"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.formatResponse(session.Language, "END", "registration_success"), nil
}

// notifyAsync sends an account notification off the USSD request path. SMS
// delivery must never block or delay a USSD response — a slow gateway can
// breach the turn deadline. Uses a detached context (the request ctx is
// cancelled the moment the handler returns).
func (h *USSDHandler) notifyAsync(ctx context.Context, send func(ctx context.Context) error) {
	go func() {
		defer background.Recover(ctx, "ussd_notification")
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		if err := send(ctx); err != nil {
			slog.ErrorContext(ctx, "notifyAsync: notification delivery failed", slog.Any("error", err))
		}
	}()
}

// isISODate is a light YYYY-MM-DD shape check — full validity is enforced by
// MoneyGram inside the webview, so we only catch obvious typos here.
func isISODate(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i, r := range s {
		if i == 4 || i == 7 {
			continue
		}
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// handleLoanAmount validates the requested amount against the active loan
// product's fiat limits, stores product defaults (duration, schedule), and
// skips directly to the confirmation screen.
func (h *USSDHandler) handleLoanAmount(ctx context.Context, session *Session, input string) (string, error) {
	cfg := h.productFor(session)
	if cfg == nil {
		return h.formatError(session.Language, "error"), nil
	}

	amount, err := strconv.ParseFloat(input, 64)
	if err != nil || amount <= 0 {
		return h.showLoanAmountMenu(session)
	}
	amountCents := int64(amount * 100)

	if amountCents < cfg.MinAmountCents {
		return "END " + Format(session.Language, "loan_min_amount", cfg.Currency, float64(cfg.MinAmountCents)/100), nil
	}
	if amountCents > cfg.MaxAmountCents {
		return "END " + Format(session.Language, "loan_max_amount", cfg.Currency, float64(cfg.MaxAmountCents)/100), nil
	}

	session.Data["loan_amount_local"] = amountCents
	session.Data["local_currency"] = cfg.Currency
	session.Data["loan_duration"] = cfg.DurationDays
	session.Data["repayment_schedule"] = cfg.RepaymentSchedule
	session.Data["product_id"] = cfg.ProductID
	if h.mobileMoneyBorrowOff {
		return h.cashPickupOnly(ctx, session)
	}
	session.CurrentMenu = "payout_method"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "payout_method")
}

// handlePayoutMethod stores the chosen disbursement rail (mobile money or cash
// pickup) and advances to confirmation. Cash pickup carries an anchor-side
// minimum that mobile money does not, so it is enforced here rather than
// against the loan product.
func (h *USSDHandler) handlePayoutMethod(ctx context.Context, session *Session, input string) (string, error) {
	switch input {
	case "1":
		if body, ok := h.cashPickupOutOfRange(ctx, session); ok {
			return body, nil
		}
		session.Data["payout_method"] = "cash_pickup"
	case "2":
		session.Data["payout_method"] = "mobile_money"
	default:
		return h.showMenu(session, "payout_method")
	}
	return h.toLoanTerms(ctx, session)
}

// payoutOptionCashPickup is the payout menu key for the MoneyGram rail.
const payoutOptionCashPickup = "1"

// cashPickupOnly sends a loan straight to cash pickup when mobile money is
// switched off. An amount outside the anchor's corridor re-prompts the amount
// with the bound, since there is no other rail to offer.
func (h *USSDHandler) cashPickupOnly(ctx context.Context, session *Session) (string, error) {
	if isMax, limitLocal, out := h.cashPickupLimit(ctx, session); out {
		for _, k := range navBackClears["payout_method"] {
			delete(session.Data, k)
		}
		currency, _ := session.Data["local_currency"].(string)
		key := "loan_cash_pickup_min_amount"
		if isMax {
			key = "loan_cash_pickup_max_amount"
		}
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return "CON " + h.withNavHint(session, "loan_amount", Format(session.Language, key, currency, limitLocal)), nil
	}
	session.Data["payout_method"] = "cash_pickup"
	return h.toLoanTerms(ctx, session)
}

// cashPickupOutOfRange reports whether the pending loan converts to an amount
// outside the anchor's withdraw corridor, returning the payout menu re-rendered
// without the cash-pickup option so the borrower can switch rails instead of
// losing the session. Leaving the option on screen would just loop them back
// here.
func (h *USSDHandler) cashPickupOutOfRange(ctx context.Context, session *Session) (string, bool) {
	isMax, limitLocal, out := h.cashPickupLimit(ctx, session)
	if !out {
		return "", false
	}
	currency, _ := session.Data["local_currency"].(string)
	msgKey := "loan_cash_pickup_min"
	if isMax {
		msgKey = "loan_cash_pickup_max"
	}

	menu, err := h.menuRegistry.Get("payout_method")
	if err != nil {
		return h.formatError(session.Language, "error"), true
	}

	// Option keys are preserved, not renumbered: the handler and the borrower's
	// session both key off "2" for mobile money.
	remaining := *menu
	remaining.Options = nil
	for _, opt := range menu.Options {
		if opt.Key == payoutOptionCashPickup {
			continue
		}
		remaining.Options = append(remaining.Options, opt)
	}

	msg := Format(session.Language, msgKey, currency, limitLocal)
	return "CON " + h.withNavHint(session, "payout_method", msg+"\n"+remaining.Render(session.Language)), true
}

// cashPickupLimit reports whether the pending loan converts to an amount
// outside the anchor's withdraw corridor, and if so which bound it breaks and
// that bound in local currency. An unavailable rate reports in range; the
// anchor enforces the corridor again at payout.
func (h *USSDHandler) cashPickupLimit(ctx context.Context, session *Session) (isMax bool, limitLocal float64, out bool) {
	if h.rateService == nil {
		return false, 0, false
	}
	currency, _ := session.Data["local_currency"].(string)
	rate, err := h.rateService.GetExchangeRate(ctx, currency)
	if err != nil || rate <= 0 {
		slog.ErrorContext(ctx, "cashPickupLimit: exchange rate unavailable", slog.String("currency", currency), slog.Any("error", err))
		return false, 0, false
	}

	fiatAmount := float64(toInt64(session.Data["loan_amount_local"])) / 100.0
	usdAmount := fiatAmount / rate

	// The origination fee is deducted from the payout, so the floor applies
	// to what is left after it.
	netShare := 1.0
	if cfg := h.productFor(session); cfg != nil && cfg.OriginationFeeBps > 0 {
		netShare = 1 - float64(cfg.OriginationFeeBps)/10_000
	}

	// Floor rounds up and ceiling rounds down, so the figure shown is always
	// one the borrower can actually transact.
	switch {
	case usdAmount*netShare < moneygram.MinWithdrawUSD:
		return false, math.Ceil(moneygram.MinWithdrawUSD / netShare * rate), true
	case usdAmount > moneygram.MaxWithdrawUSD:
		return true, math.Floor(moneygram.MaxWithdrawUSD * rate), true
	default:
		return false, 0, false
	}
}

// toLoanTerms moves a loan with a chosen payout method to the terms screen.
func (h *USSDHandler) toLoanTerms(ctx context.Context, session *Session) (string, error) {
	session.CurrentMenu = "loan_terms"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.showLoanTerms(ctx, session)
}

// loanTerms returns the borrower policy terms to disclose, or nil when the
// loan service has none.
func (h *USSDHandler) loanTerms(ctx context.Context) (*LoanTerms, error) {
	provider, ok := h.loanService.(LoanTermsProvider)
	if !ok {
		return nil, nil //nolint:nilnil // no provider means no borrower policy to disclose
	}
	return provider.GetLoanTerms(ctx)
}

// showLoanTerms discloses the maximum APR, the most the borrower could repay
// by the due date, and the late-payment tiers before the PIN screen. With no
// borrower policy in force there is nothing to disclose and the flow goes
// straight to confirmation.
func (h *USSDHandler) showLoanTerms(ctx context.Context, session *Session) (string, error) {
	terms, err := h.loanTerms(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "loan terms unavailable", slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	if terms == nil {
		delete(session.Data, loanDisclosureKey)
		session.CurrentMenu = "loan_confirm"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showLoanConfirmation(ctx, session)
	}
	cfg := h.productFor(session)
	if cfg == nil {
		return h.formatError(session.Language, "error"), nil
	}
	d := NewLoanDisclosure(session.Language, cfg.Currency, float64(toInt64(session.Data["loan_amount_local"]))/100,
		cfg.DurationDays, time.Now(), *terms)
	if err := setDisclosure(session, d); err != nil {
		return "", err
	}
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return "CON " + h.withNavHint(session, "loan_terms", d.Text), nil
}

// backToLoanTerms is the back step from confirmation. With no terms to
// disclose the terms step was skipped, so back continues to the payout menu.
func (h *USSDHandler) backToLoanTerms(ctx context.Context, session *Session) (string, error) {
	terms, err := h.loanTerms(ctx)
	if err == nil && terms != nil {
		return h.showLoanTerms(ctx, session)
	}
	for _, k := range navBackClears["loan_terms"] {
		delete(session.Data, k)
	}
	if h.mobileMoneyBorrowOff {
		for _, k := range navBackClears["payout_method"] {
			delete(session.Data, k)
		}
		session.CurrentMenu = "loan_amount"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showLoanAmountMenu(session)
	}
	session.CurrentMenu = "payout_method"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.showMenu(session, "payout_method")
}

// handleLoanTerms accepts the terms and moves to the PIN screen.
func (h *USSDHandler) handleLoanTerms(ctx context.Context, session *Session, input string) (string, error) {
	if input != "1" {
		return h.showLoanTerms(ctx, session)
	}
	session.CurrentMenu = "loan_confirm"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.showLoanConfirmation(ctx, session)
}

// handleLoanConfirm accepts the PIN entered on the confirmation screen. The
// terms and the PIN gate are one screen, so entering a correct PIN is both the
// acceptance of the displayed terms and the authorization to borrow — there is
// no separate keystroke to agree.
func (h *USSDHandler) handleLoanConfirm(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.submitLoan(ctx, session)
	}

	if !isPINShaped(input) {
		return h.showLoanConfirmationWith(ctx, session, GetLocalizedMessage(session.Language, "loan_confirm_pin_format"))
	}

	ok, err := h.pinService.VerifyPIN(ctx, session.UserID, input)
	if err != nil {
		if errors.Is(err, pinPkg.ErrAccountLocked) {
			return h.formatLockedMessage(ctx, session), nil
		}
		slog.ErrorContext(ctx, "VerifyPIN system error", slog.String("current_menu", session.CurrentMenu), slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	if !ok {
		// Wrong PIN — the service has already sent the alert SMS and
		// incremented the attempt counter. Re-show the terms alongside the
		// warning so the user never types a PIN against a loan they can no
		// longer see.
		remaining := h.getRemainingAttempts(ctx, session.UserID)
		if remaining <= 0 {
			return h.formatLockedMessage(ctx, session), nil
		}
		warning := fmt.Sprintf(GetLocalizedMessage(session.Language, "pin_wrong"), remaining)
		return h.showLoanConfirmationWith(ctx, session, warning)
	}

	return h.submitLoan(ctx, session)
}

// isPINShaped reports whether input could be a PIN entry. It checks shape only
// — length and digits — deliberately not the strength rules ValidatePIN applies
// at creation, since an account may hold a PIN that predates those rules and
// must still be able to authenticate.
func isPINShaped(input string) bool {
	if len(input) != pinPkg.PINLength {
		return false
	}
	for _, r := range input {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// submitLoan executes the actual loan request after all gates (PIN, eligibility)
// have passed. KEStoUSDC conversion happens in the adapter's RequestLoan method,
// so this function passes the fiat amount and lets the adapter handle conversion.
func (h *USSDHandler) submitLoan(ctx context.Context, session *Session) (string, error) {
	if h.userService == nil || h.loanService == nil {
		return h.formatError(session.Language, "error"), nil
	}
	acceptedAt := time.Now().UTC()

	// Get loan details from session.
	duration := toInt(session.Data["loan_duration"])
	schedule, _ := session.Data["repayment_schedule"].(string)
	productID, _ := session.Data["product_id"].(string)

	// Fetch exchange rate for KES to USDC conversion.
	localAmount := toInt64(session.Data["loan_amount_local"])
	localCurrency, _ := session.Data["local_currency"].(string)

	// Get user and first account.
	userData, accounts, err := h.userService.GetUserWithAccounts(ctx, session.UserID)
	if err != nil || len(accounts) == 0 {
		return h.formatError(session.Language, "error"), nil
	}

	var accountID, stellarAddress string
	var accountIndex uint32
	if accMap, ok := accounts[0].(map[string]any); ok {
		if id, ok := accMap["id"].(string); ok {
			accountID = id
		}
		if pk, ok := accMap["public_key"].(string); ok {
			stellarAddress = pk
		}
		// account_index is the BIP-44 derivation index used to derive this
		// Stellar account from the treasury seed. Reuse it as the MG SEP-10
		// child-account index so the memo is stable across restarts.
		if v, ok := accMap["account_index"].(int); ok && v >= 0 {
			accountIndex = uint32(v)
		}
	}

	// Extract user disbursement details for off-ramp. The bio fields are
	// optional SEP-9 prefill for MoneyGram cash pickup (empty when the user
	// skipped them at registration — MoneyGram then collects them in its
	// webview).
	var recipientName, nationalID, countryCode, networkCode, networkName string
	var birthDate, address, city, postalCode string
	if userMap, ok := userData.(map[string]any); ok {
		if v, ok := userMap["full_name"].(string); ok {
			recipientName = v
		}
		if v, ok := userMap["national_id"].(string); ok {
			nationalID = v
		}
		if v, ok := userMap["country_code"].(string); ok {
			countryCode = v
		}
		if v, ok := userMap["momo_network_code"].(string); ok {
			networkCode = v
		}
		if v, ok := userMap["momo_network_name"].(string); ok {
			networkName = v
		}
		if v, ok := userMap["birth_date"].(string); ok {
			birthDate = v
		}
		if v, ok := userMap["address"].(string); ok {
			address = v
		}
		if v, ok := userMap["city"].(string); ok {
			city = v
		}
		if v, ok := userMap["postal_code"].(string); ok {
			postalCode = v
		}
	}

	// Fire off the disbursement pipeline asynchronously so the USSD session
	// ends immediately. The user is notified via SMS on success or failure.
	payoutMethod, _ := session.Data["payout_method"].(string)

	sellRate, rampProvider, err := h.quoteDisbursement(ctx, payoutMethod, localAmount, localCurrency, countryCode)
	if err != nil {
		slog.ErrorContext(ctx, "submitLoan: failed to get exchange rate", slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	// Convert local currency to USDC stroops: (fiat / rate) * 1e7
	fiatAmount := float64(localAmount) / 100.0
	usdcStroops := int64(fiatAmount / sellRate * 1e7)

	loanReq := &LoanRequest{
		UserID:          session.UserID,
		AccountID:       accountID,
		StellarAddress:  stellarAddress,
		ProductID:       productID,
		PhoneNumber:     session.PhoneNumber,
		RecipientName:   recipientName,
		NationalID:      nationalID,
		CountryCode:     countryCode,
		NetworkCode:     networkCode,
		NetworkName:     networkName,
		PrincipalAmount: usdcStroops,
		PrincipalAsset:  "USDC",
		DurationDays:    duration,
		RepaymentSched:  schedule,
		LocalAmount:     localAmount,
		LocalCurrency:   localCurrency,
		ConversionRate:  sellRate,
		PayoutMethod:    payoutMethod,
		RampProvider:    rampProvider,
		BirthDate:       birthDate,
		Address:         address,
		City:            city,
		PostalCode:      postalCode,
	}
	// Cash-pickup needs the per-user Stellar derivation index so the MG
	// poller can re-derive the SEP-10 child memo on restart. This is the
	// real BIP-44 account_index from the accounts row, not a hash. Always set:
	// cash-pickup uses it for the SEP-10 child memo, and the disbursement
	// pipeline uses it to ensure the on-chain identity exists before lending.
	loanReq.ChildAccountIndex = accountIndex
	loanReq.Language = session.Language
	loanReq.AcceptedAt = acceptedAt
	if loanReq.Disclosure, err = disclosureFrom(session); err != nil {
		slog.WarnContext(ctx, "submitLoan: accepted disclosure unreadable, loan proceeds without it", slog.String("user_id", session.UserID), slog.Any("error", err))
	}
	go func() {
		defer background.Recover(ctx, "loan_request")
		// Detached so the pipeline isn't cancelled when the USSD request
		// context expires.
		bgCtx := context.WithoutCancel(ctx)
		if _, err := h.loanService.RequestLoan(bgCtx, loanReq); err != nil {
			slog.ErrorContext(bgCtx, "async loan disbursement failed", slog.String("user_id", loanReq.UserID), slog.Any("error", err))
		}
	}()

	localKES := float64(localAmount) / 100
	return "END " + Format(session.Language, "loan_processing", localCurrency, localKES), nil
}

// quoteDisbursement prices the loan before anything is borrowed. Mobile money
// is quoted by the provider that will execute it when the rate service can
// route; otherwise, and for cash pickup, the shared rate applies and no
// provider is pinned.
func (h *USSDHandler) quoteDisbursement(ctx context.Context, payoutMethod string, localAmount int64, currency, country string) (rate float64, provider string, err error) {
	if h.rateService == nil {
		return 153.50, "", nil
	}
	if quoter, ok := h.rateService.(DisbursementQuoter); ok && isMobileMoney(payoutMethod) {
		q, err := quoter.QuoteDisbursement(ctx, DisbursementQuoteRequest{
			LocalAmount: localAmount, LocalCurrency: currency, CountryCode: country,
		})
		if err == nil && q.SellRate > 0 {
			return q.SellRate, q.Provider, nil
		}
		slog.WarnContext(ctx, "submitLoan: routed quote unavailable, using the shared rate", slog.Any("error", err))
	}
	rate, err = h.rateService.GetExchangeRate(ctx, currency)
	return rate, "", err
}

func isMobileMoney(payoutMethod string) bool {
	return payoutMethod == "" || payoutMethod == "mobile_money"
}

// handleMyLoans texts the borrower a statement of their current loan rather
// than rendering it on screen. A statement runs to reference, amount and due
// date, which crowds a 160-character USSD display and is gone the moment the
// session ends; an SMS stays on the handset to refer back to at an agent.
func (h *USSDHandler) handleMyLoans(ctx context.Context, session *Session) (string, error) {
	if h.loanService == nil {
		return h.formatResponse(session.Language, "END", "no_loans"), nil
	}

	loans, err := h.loanService.GetUserLoans(ctx, session.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "could not load the user's loans", slog.String("user_id", session.UserID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	if len(loans) == 0 {
		return h.formatResponse(session.Language, "END", "no_loans"), nil
	}

	if !isQuotable(loanStatus(loans[0])) {
		// No origination borrow_index yet, so there is nothing to price
		// against. Say the loan is still processing rather than reporting a
		// failure the borrower cannot act on.
		return h.formatResponse(session.Language, "END", "my_loans_processing"), nil
	}

	note, ok := h.loanStatement(ctx, session, loans[0])
	if !ok {
		return h.formatError(session.Language, "error"), nil
	}

	if err := h.loanNotifier.NotifyLoanStatement(ctx, note); err != nil {
		slog.ErrorContext(ctx, "handleMyLoans: statement SMS failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	return h.formatResponse(session.Language, "END", "my_loans_sent"), nil
}

// loanStatus reads the status off a GetUserLoans record.
func loanStatus(loan any) string {
	loanMap, ok := loan.(map[string]any)
	if !ok {
		return ""
	}
	st, _ := loanMap["status"].(string)
	return st
}

// isQuotable reports whether a loan has reached a state where the vault holds
// an origination borrow_index to price against. Before disbursement there is
// none, so a quote failure there is the normal case rather than an error.
func isQuotable(status string) bool {
	switch strings.ToLower(status) {
	case "disbursed", "repaid", "defaulted", "recovered":
		return true
	default:
		return false
	}
}

// loanStatement builds the notification the statement SMS renders from.
func (h *USSDHandler) loanStatement(ctx context.Context, session *Session, loan any) (contracts.LoanNotification, bool) {
	loanMap, ok := loan.(map[string]any)
	if !ok {
		return contracts.LoanNotification{}, false
	}

	note := contracts.LoanNotification{
		PhoneNumber: session.PhoneNumber,
		UserID:      session.UserID,
		Language:    session.Language,
	}

	if id, ok := loanMap["id"].(string); ok {
		note.LoanID = id
	}
	if ref, ok := loanMap["loan_reference"].(*string); ok && ref != nil {
		note.LoanReference = *ref
	}
	if st, ok := loanMap["status"].(string); ok {
		note.Status = st
	}
	if due, ok := loanMap["due_date"].(*time.Time); ok {
		note.DueDate = due
	}

	if note.LoanID == "" || note.LoanReference == "" {
		slog.InfoContext(ctx, "loanStatement: loan record lacks an id or reference", slog.String("phone_number", phone.Redact(session.PhoneNumber)))
		return contracts.LoanNotification{}, false
	}

	quote, err := h.loanService.GetRepaymentQuote(ctx, note.LoanID)
	if err != nil {
		slog.ErrorContext(ctx, "loanStatement: quote failed", slog.String("loan_reference", note.LoanReference), slog.Any("error", err))
		return contracts.LoanNotification{}, false
	}

	note.Amount = quote.AmountUSDCStroops
	note.DisplayAmount = float64(quote.AmountLocalCents) / 100.0
	note.DisplayCurrency = quote.LocalCurrency

	return note, true
}

// handleRepayLoan handles loan repayment
func (h *USSDHandler) handleRepayLoan(ctx context.Context, session *Session, _ string) (string, error) {
	if h.loanService == nil {
		return h.formatResponse(session.Language, "END", "no_active_loans"), nil
	}

	chosen, found, err := h.newestRepayableLoan(ctx, session)
	if err != nil {
		return h.formatError(session.Language, "error"), nil
	}
	if !found {
		return h.formatResponse(session.Language, "END", "no_active_loans"), nil
	}

	session.Data["repay_loan_id"] = chosen.ID
	session.Data["repay_loan_ref"] = chosen.Reference
	session.Data["repay_payoff_stroops"] = chosen.PayoffStroops
	// Carried across the turn so the confirmation screen quotes the same
	// figure the borrower just saw, without re-running the FX cascade.
	session.Data["repay_display_amount"] = chosen.DisplayAmount
	session.Data["repay_local_cents"] = chosen.LocalCents
	session.Data["repay_local_currency"] = chosen.LocalCurrency
	session.Data["repay_mpesa_status"] = chosen.RepaymentStatus
	session.Data["repay_provider"] = chosen.RepaymentProvider
	session.CurrentMenu = "repay_rail"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showRepayRailMenu(session, chosen)
}

// repayLoanChoice is the loan the repay screens act on.
type repayLoanChoice struct {
	ID                string
	Reference         string
	PayoffStroops     int64
	DisplayAmount     string
	LocalCents        int64
	LocalCurrency     string
	RepaymentStatus   string
	RepaymentProvider string
}

// cashRailEligible reports whether this payoff sits inside MoneyGram's cash-in
// corridor. Both ends are theirs, so a payoff outside the range is refused at
// their counter rather than by us, after the borrower has already travelled.
func (c repayLoanChoice) cashRailEligible() bool {
	return c.PayoffStroops >= MinMoneyGramDepositStroops &&
		c.PayoffStroops <= MaxMoneyGramDepositStroops
}

// newestRepayableLoan returns the borrower's most recent outstanding loan.
func (h *USSDHandler) newestRepayableLoan(ctx context.Context, session *Session) (repayLoanChoice, bool, error) {
	loans, err := h.loanService.GetUserLoans(ctx, session.UserID)
	if err != nil {
		return repayLoanChoice{}, false, err
	}

	for _, raw := range loans {
		loanMap, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		status, _ := loanMap["status"].(string)
		if status != "disbursed" && status != "defaulted" {
			continue
		}

		choice := repayLoanChoice{Reference: "N/A", DisplayAmount: "\u2014"}
		if id, ok := loanMap["id"].(string); ok {
			choice.ID = id
		}
		if ref, ok := loanMap["loan_reference"].(*string); ok && ref != nil {
			choice.Reference = *ref
		}
		if rs, ok := loanMap["repayment_status"].(string); ok {
			choice.RepaymentStatus = rs
		}
		if rp, ok := loanMap["repayment_provider"].(string); ok {
			choice.RepaymentProvider = rp
		}
		if choice.ID != "" {
			// The quote hard-fails rather than serving a stale figure, so a
			// loan with no quote is still offered — with the amount blanked and
			// the cash rail withheld, since an unknown payoff cannot clear a
			// floor.
			if quote, err := h.loanService.GetRepaymentQuote(ctx, choice.ID); err == nil {
				choice.PayoffStroops = quote.AmountUSDCStroops
				choice.DisplayAmount = formatOwed(quote)
				choice.LocalCents = quote.AmountLocalCents
				choice.LocalCurrency = quote.LocalCurrency
			} else {
				slog.ErrorContext(ctx, "repayment quote failed", slog.String("loan_id", choice.ID), slog.Any("error", err))
			}
		}
		return choice, true, nil
	}
	return repayLoanChoice{}, false, nil
}

// repayRail is one selectable line of the repay rail menu, numbered by
// position so the choice dispatch always matches what was rendered.
type repayRail struct {
	key   string
	label string
}

// repayRails lists the rails this loan can use, in display order. An open
// repayment — any provider, initiated or funds received — blocks every rail:
// a second payment against the same loan is a double payment we cannot
// reverse, so the borrower waits for the open one to settle or lapse. There
// is no cancel; the open rail releases on its own window.
func (h *USSDHandler) repayRails(session *Session, chosen repayLoanChoice) []repayRail {
	if anyRepaymentOpen(session) {
		return nil
	}
	var rails []repayRail
	if chosen.cashRailEligible() {
		rails = append(rails, repayRail{key: "cash", label: "repay_rail_cash"})
	}
	if h.repayPaybill != "" || h.mpesaPrompter != nil || h.carrierPrompter != nil {
		rails = append(rails, repayRail{key: "mobile", label: "repay_rail_mobile"})
	}
	return rails
}

// anyRepaymentOpen reports whether a repayment is in flight on any rail.
// funds_received counts: the money has landed but the loan is not yet settled,
// so another payment could still double it up.
func anyRepaymentOpen(session *Session) bool {
	switch stringFromSession(session, "repay_mpesa_status") {
	case "initiated", "funds_received":
		return true
	}
	return false
}

// mobileRepayRails lists the mobile-money options for this loan, in display
// order: the prompt first (it is the one-tap path), then the paybill when one
// is configured. An open repayment — any provider — empties the list: the open rail
// must settle or lapse before another is offered.
//
// A prompt can only reach a wallet on the network the borrower is dialing
// from, so a network the gateway reports narrows the prompts to that one. A
// network guessed from the number's prefix only orders them, since a ported
// number keeps its old prefix.
func (h *USSDHandler) mobileRepayRails(session *Session) []repayRail {
	if anyRepaymentOpen(session) {
		return nil
	}
	network, reported := promptNetwork(session)
	mpesa := repayRail{key: "mpesa", label: "repay_rail_mpesa"}
	airtel := repayRail{key: "airtel", label: "repay_rail_airtel"}
	prompts := []repayRail{mpesa, airtel}
	if network == phone.OperatorAirtel {
		prompts = []repayRail{airtel, mpesa}
	}

	var rails []repayRail
	for _, rail := range prompts {
		switch {
		case rail.key == "mpesa" && h.mpesaPrompter == nil,
			rail.key == "airtel" && h.carrierPrompter == nil,
			reported && rail.key == "mpesa" && network != phone.OperatorSafaricom,
			reported && rail.key == "airtel" && network != phone.OperatorAirtel:
			continue
		}
		rails = append(rails, rail)
	}
	if h.repayPaybill != "" {
		rails = append(rails, repayRail{key: "paybill", label: "repay_mobile_paybill"})
	}
	return rails
}

// promptNetwork returns the operator a repayment prompt for this session
// would reach, and whether the gateway reported it. The session's network
// code is the network the SIM is on, so it holds for ported numbers; without
// one, the number's prefix allocation is the best guess.
func promptNetwork(session *Session) (phone.KenyaOperator, bool) {
	if m, ok := NetworkMappings[session.NetworkCode]; ok && m.Country == "KE" && m.MomoNetworkCode != "SANDBOX" {
		switch m.MomoNetworkCode {
		case "MPESA":
			return phone.OperatorSafaricom, true
		case "AIRTEL":
			return phone.OperatorAirtel, true
		default:
			return phone.OperatorUnknown, true
		}
	}
	return phone.KenyaOperatorByPrefix(session.PhoneNumber), false
}

// showRepayRailMenu offers the ways this particular loan can be repaid.
//
// The menu is conditional rather than fixed: MoneyGram's 15 USDC floor is a
// hard limit on their side, so a small loan simply cannot use the cash rail
// and offering it would only produce a rejection at the counter.
func (h *USSDHandler) showRepayRailMenu(session *Session, chosen repayLoanChoice) (string, error) {
	// An open repayment blocks every rail — say so and end, rather than render
	// an empty menu. The open rail releases on its own window.
	if anyRepaymentOpen(session) {
		if stringFromSession(session, "repay_provider") == "moneygram" {
			return h.formatResponse(session.Language, "END",
				Format(session.Language, "repay_mg_inflight", chosen.DisplayAmount)), nil
		}
		return h.formatResponse(session.Language, "END",
			Format(session.Language, "repay_open_inflight", chosen.DisplayAmount)), nil
	}

	var body strings.Builder
	body.WriteString(Format(session.Language, "repay_rail_header", chosen.Reference, chosen.DisplayAmount))

	rails := h.repayRails(session, chosen)
	for i, rail := range rails {
		fmt.Fprintf(&body, "\n%d. %s", i+1, GetLocalizedMessage(session.Language, rail.label))
	}
	if len(rails) == 0 {
		return h.formatResponse(session.Language, "END", "repay_no_rail"), nil
	}
	return h.conNavText(session, body.String()), nil
}

// showRepayMobileMenu lists the mobile-money options. An open repayment
// empties the list and shows only the in-flight notice, so the borrower sees
// the state of the open rail with no way to start a second.
func (h *USSDHandler) showRepayMobileMenu(session *Session, chosen repayLoanChoice) (string, error) {
	if anyRepaymentOpen(session) {
		status := stringFromSession(session, "repay_mpesa_status")
		switch {
		case stringFromSession(session, "repay_provider") == "moneygram":
			return h.formatResponse(session.Language, "END",
				Format(session.Language, "repay_mg_inflight", chosen.DisplayAmount)), nil
		case status == "funds_received":
			return h.formatResponse(session.Language, "END",
				Format(session.Language, "repay_mpesa_received", chosen.DisplayAmount)), nil
		default:
			return h.formatResponse(session.Language, "END",
				Format(session.Language, "repay_mpesa_inflight", chosen.DisplayAmount)), nil
		}
	}

	var body strings.Builder
	body.WriteString(Format(session.Language, "repay_mobile_header", chosen.DisplayAmount))

	rails := h.mobileRepayRails(session)
	if len(rails) == 0 {
		return h.formatResponse(session.Language, "END", "repay_no_rail"), nil
	}
	for i, rail := range rails {
		label := GetLocalizedMessage(session.Language, rail.label)
		if total, ok := h.promptTotalWithFee(session, rail.key); ok {
			label = Format(session.Language, "repay_rail_with_fee", label, total)
		}
		fmt.Fprintf(&body, "\n%d. %s", i+1, label)
	}
	return h.conNavText(session, body.String()), nil
}

// promptTotalWithFee is what a prompt on rail is estimated to ask for when its
// collector adds a fee: the payoff in whole units, as prompts collect, plus
// that fee.
func (h *USSDHandler) promptTotalWithFee(session *Session, rail string) (string, bool) {
	cents := int64FromSession(session, "repay_local_cents")
	currency := stringFromSession(session, "repay_local_currency")
	if h.promptFee == nil || cents <= 0 || currency == "" {
		return "", false
	}
	whole := (cents + 99) / 100 * 100
	fee, ok := h.promptFee(rail, whole, currency)
	if !ok || fee <= 0 {
		return "", false
	}
	return minorAmount(currency, whole+fee), true
}

// handleRepayRail acts on the borrower's choice of repayment rail. The number
// maps back to the rail by position, so renumbering a rail never desyncs the
// dispatch from the screen.
func (h *USSDHandler) handleRepayRail(ctx context.Context, session *Session, input string) (string, error) {
	chosen := repayLoanChoice{
		ID:            stringFromSession(session, "repay_loan_id"),
		Reference:     stringFromSession(session, "repay_loan_ref"),
		PayoffStroops: int64FromSession(session, "repay_payoff_stroops"),
		DisplayAmount: stringFromSession(session, "repay_display_amount"),
	}
	if chosen.ID == "" {
		return h.formatError(session.Language, "session_expired"), nil
	}

	rails := h.repayRails(session, chosen)
	i, err := strconv.Atoi(strings.TrimSpace(input))
	if err != nil || i < 1 || i > len(rails) {
		return h.conNavText(session, GetLocalizedMessage(session.Language, "invalid_option")), nil
	}
	switch rails[i-1].key {
	case "cash":
		return h.startCashRepayment(ctx, session, chosen)
	case "mobile":
		session.CurrentMenu = "repay_mobile"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showRepayMobileMenu(session, chosen)
	}
	return h.conNavText(session, GetLocalizedMessage(session.Language, "invalid_option")), nil
}

// handleRepayMobile acts on the mobile-money sub-menu choice.
func (h *USSDHandler) handleRepayMobile(ctx context.Context, session *Session, input string) (string, error) {
	chosen := repayLoanChoice{
		ID:            stringFromSession(session, "repay_loan_id"),
		Reference:     stringFromSession(session, "repay_loan_ref"),
		PayoffStroops: int64FromSession(session, "repay_payoff_stroops"),
		DisplayAmount: stringFromSession(session, "repay_display_amount"),
	}
	if chosen.ID == "" {
		return h.formatError(session.Language, "session_expired"), nil
	}

	rails := h.mobileRepayRails(session)
	input = strings.TrimSpace(input)
	if input == "" {
		return h.showRepayMobileMenu(session, chosen)
	}
	i, err := strconv.Atoi(input)
	if err != nil || i < 1 || i > len(rails) {
		return h.conNavText(session, GetLocalizedMessage(session.Language, "invalid_option")), nil
	}
	switch rails[i-1].key {
	case "mpesa":
		return h.startMpesaRepayment(ctx, session, chosen)
	case "airtel":
		return h.startAirtelRepayment(ctx, session, chosen)
	case "paybill":
		return h.showPaybill(ctx, session, chosen)
	}
	return h.conNavText(session, GetLocalizedMessage(session.Language, "invalid_option")), nil
}

// startMpesaRepayment pushes an STK prompt for the payoff. Acceptance puts
// the loan in flight; the session records the status so the menu shows it if
// the borrower comes straight back.
func (h *USSDHandler) startMpesaRepayment(ctx context.Context, session *Session, chosen repayLoanChoice) (string, error) {
	if h.mpesaPrompter == nil {
		return h.formatError(session.Language, "error"), nil
	}
	prompted, err := h.mpesaPrompter.PromptRepayment(ctx, chosen.ID, session.PhoneNumber)
	if err != nil {
		slog.ErrorContext(ctx, "mpesa prompt refused", slog.String("loan_id", chosen.ID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	session.Data["repay_mpesa_status"] = "initiated"
	session.Data["repay_provider"] = "mpesa"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.formatResponse(session.Language, "END", promptedMessage(session.Language, "repay_mpesa_sent", prompted, chosen.DisplayAmount)), nil
}

// startAirtelRepayment pushes an Airtel USSD payment request for the payoff.
//
// The screen says the request is on its way, not that it is paid: Airtel
// acknowledges the push, and the enquiry poller is what decides whether the
// money actually moved.
func (h *USSDHandler) startAirtelRepayment(ctx context.Context, session *Session, chosen repayLoanChoice) (string, error) {
	if h.carrierPrompter == nil {
		return h.formatError(session.Language, "error"), nil
	}
	prompted, err := h.carrierPrompter.PromptRepaymentVia(ctx, chosen.ID, session.PhoneNumber, "airtel")
	if err != nil {
		slog.ErrorContext(ctx, "airtel prompt refused", slog.String("loan_id", chosen.ID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	// The session's in-flight key is rail-agnostic despite its name; the
	// provider beside it is what distinguishes the rails on re-entry.
	session.Data["repay_mpesa_status"] = "initiated"
	session.Data["repay_provider"] = "airtel"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.formatResponse(session.Language, "END", promptedMessage(session.Language, "repay_airtel_sent", prompted, chosen.DisplayAmount)), nil
}

// startCashRepayment locks the payoff and opens a MoneyGram cash deposit.
func (h *USSDHandler) startCashRepayment(ctx context.Context, session *Session, chosen repayLoanChoice) (string, error) {
	if h.loanService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	// Returns before the deposit exists — see LoanService.InitiateRepayment.
	// Only a refusal to start is reported here; everything after arrives by SMS.
	if err := h.loanService.InitiateRepayment(ctx, chosen.ID, session.PhoneNumber); err != nil {
		slog.ErrorContext(ctx, "initiate repayment refused", slog.String("loan_id", chosen.ID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	// Mark the in-flight repayment as MoneyGram's so a borrower who re-enters
	// the menu before the poller stamps the provider sees the cash route, not
	// a phantom M-Pesa prompt.
	session.Data["repay_mpesa_status"] = "initiated"
	session.Data["repay_provider"] = "moneygram"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	// The amount comes from the quote already on screen, not from the
	// initiation, so this renders without waiting on MoneyGram.
	return h.formatResponse(session.Language, "END",
		Format(session.Language, "repay_cash_sent", chosen.DisplayAmount)), nil
}

// showPaybill renders the mobile-money payment details and texts them to the
// borrower, since the session ends before they can type the numbers into the
// M-Pesa menu. No payment is initiated: the borrower pays from their own
// mobile-money menu, and the loan reference is what attributes it.
func (h *USSDHandler) showPaybill(ctx context.Context, session *Session, chosen repayLoanChoice) (string, error) {
	if h.repayPaybill == "" {
		return h.formatResponse(session.Language, "END", "repay_no_rail"), nil
	}

	// DisplayAmount is a pre-rendered "KES 1234.56" string, so the SMS parses
	// it back into the fields the template formats. Parsing what we just
	// rendered is ugly but keeps the notification contract numeric.
	h.sendPaybillSMS(ctx, session, chosen)

	return h.formatResponse(session.Language, "END",
		Format(session.Language, "repay_paybill", chosen.DisplayAmount, h.repayPaybill, chosen.Reference)), nil
}

// sendPaybillSMS texts the paybill instructions. Best effort: the USSD screen
// already carries the same details, so a failed send is logged, not reported.
func (h *USSDHandler) sendPaybillSMS(ctx context.Context, session *Session, chosen repayLoanChoice) {
	amount, currency := parseDisplayAmount(chosen.DisplayAmount)
	err := h.loanNotifier.NotifyRepaymentPaybill(ctx, contracts.LoanNotification{
		LoanID:          chosen.ID,
		LoanReference:   chosen.Reference,
		PhoneNumber:     session.PhoneNumber,
		PaybillNumber:   h.repayPaybill,
		DisplayAmount:   amount,
		DisplayCurrency: currency,
	})
	if err != nil {
		slog.ErrorContext(ctx, "paybill SMS failed", slog.String("loan_id", chosen.ID), slog.Any("error", err))
	}
}

// parseDisplayAmount splits a rendered "KES 1,234.56" figure back into its
// parts for the notification fields. A figure it cannot read degrades to
// zero-values — the SMS then prints 0.00, which is bad copy but never wrong
// about where the money goes.
func parseDisplayAmount(s string) (float64, string) {
	parts := strings.Fields(s)
	if len(parts) != 2 {
		return 0, ""
	}
	amount, err := strconv.ParseFloat(strings.ReplaceAll(parts[1], ",", ""), 64)
	if err != nil {
		return 0, parts[0]
	}
	return amount, parts[0]
}

// promptedAmount is the figure the borrower's prompt shows, else the quote.
func promptedAmount(p PromptedRepayment, quoted string) string {
	if p.AmountMinor <= 0 || p.Currency == "" {
		return quoted
	}
	return minorAmount(p.Currency, p.AmountMinor)
}

// promptedMessage is the prompt-sent screen, noting the collector's fee when
// the prompt carries one.
func promptedMessage(language, key string, p PromptedRepayment, quoted string) string {
	if p.FeeMinor > 0 && p.Currency != "" && p.AmountMinor > p.FeeMinor {
		return Format(language, key+"_fee", minorAmount(p.Currency, p.AmountMinor))
	}
	return Format(language, key, promptedAmount(p, quoted))
}

func minorAmount(currency string, minor int64) string {
	return fmt.Sprintf("%s %.2f", currency, float64(minor)/100.0)
}

// formatOwed renders what the borrower owes, in their own currency.
func formatOwed(quote *RepaymentQuote) string {
	if quote == nil {
		return "\u2014"
	}
	if quote.AmountLocalCents > 0 && quote.LocalCurrency != "" {
		return fmt.Sprintf("%s %.2f", quote.LocalCurrency, float64(quote.AmountLocalCents)/100.0)
	}
	return formatUSDC(quote.AmountUSDCStroops)
}

// formatUSDC renders stroops as a USDC amount. Used where the figure must be
// the one MoneyGram actually charges — the deposit amount and the SMS.
func formatUSDC(stroops int64) string {
	return fmt.Sprintf("USDC %.2f", float64(stroops)/1e7)
}

func stringFromSession(session *Session, key string) string {
	v, _ := session.Data[key].(string)
	return v
}

// int64FromSession reads a number back out of session data, which round-trips
// through JSON and so returns float64 for anything stored as an integer.
func int64FromSession(session *Session, key string) int64 {
	switch v := session.Data[key].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// handleMyAccount handles the account submenu (PIN Manager, Change Language).
func (h *USSDHandler) handleMyAccount(ctx context.Context, session *Session, input string) (string, error) {
	switch input {
	case "1": // PIN Manager
		session.CurrentMenu = "pin_manager"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMenu(session, "pin_manager")
	case "2": // Change Language
		session.CurrentMenu = "language_select"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showLanguageMenu(session)
	case "3": // Personal details — optional SEP-9 bio for faster cash pickup.
		session.CurrentMenu = "my_details"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMyDetails(ctx, session, "")
	case "0": // Main Menu
		session.CurrentMenu = "main"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMainMenu(session)
	default:
		return h.showAccountMenu(ctx, session)
	}
}

// Menu display helpers

func (h *USSDHandler) showMainMenu(session *Session) (string, error) {
	menu, _ := h.menuRegistry.Get("main")
	return "CON " + menu.Render(session.Language), nil
}

func (h *USSDHandler) showLanguageMenu(session *Session) (string, error) {
	menu, _ := h.menuRegistry.Get("language_select")
	return "CON " + menu.Render(session.Language), nil
}

func (h *USSDHandler) showRegistrationMenu(session *Session) (string, error) {
	session.CurrentMenu = "register"
	menu, _ := h.menuRegistry.Get("register")
	return "CON " + h.withNavHint(session, "register", menu.Render(session.Language)), nil
}

func (h *USSDHandler) showLoanAmountMenu(session *Session) (string, error) {
	cfg := h.productFor(session)
	if cfg == nil {
		return h.formatError(session.Language, "error"), nil
	}
	minFiat := float64(cfg.MinAmountCents) / 100
	maxFiat := float64(cfg.MaxAmountCents) / 100
	body := Format(session.Language, "loan_amount_prompt", cfg.Currency, minFiat, maxFiat)
	return "CON " + h.withNavHint(session, "loan_amount", body), nil
}

// showAccountMenu renders My Account, prefixed with a non-blocking nudge while
// the account is missing security questions. The nudge is advisory only —
// nothing is gated on it — and is the in-menu counterpart to the welcome SMS
// for users who ignored it.
func (h *USSDHandler) showAccountMenu(ctx context.Context, session *Session) (string, error) {
	body, err := h.renderAccountMenu(session)
	if err != nil {
		return "", err
	}
	if h.pinService != nil && session.UserID != "" {
		if ids, qErr := h.pinService.GetUserQuestionIDs(ctx, session.UserID); qErr == nil && len(ids) == 0 {
			return "CON " + GetLocalizedMessage(session.Language, "badge_no_security_q") + "\n" + body, nil
		}
	}
	return "CON " + body, nil
}

func (h *USSDHandler) renderAccountMenu(session *Session) (string, error) {
	menu, err := h.menuRegistry.Get("my_account")
	if err != nil {
		return "", ussdErr("render_menu", session).With("menu", "my_account").Code(pkgErrors.CodeBuildFailed).Wrapf(err, "could not render the menu")
	}
	return menu.Render(session.Language), nil
}

// showLoanConfirmation displays the terms — principal amount and duration, plus
// the origination fee and net payout when the product charges one — above the
// PIN prompt that accepts them. APR, estimated total, and exchange
// rate are intentionally omitted: the repayment total is computed later and the
// APR is dynamic.
func (h *USSDHandler) showLoanConfirmation(ctx context.Context, session *Session) (string, error) {
	return h.showLoanConfirmationWith(ctx, session, "")
}

// showLoanConfirmationWith renders the confirmation screen with an optional
// leading notice — a wrong-PIN warning or a format reminder. The notice goes
// above the terms so the terms stay adjacent to the PIN prompt they authorize.
func (h *USSDHandler) showLoanConfirmationWith(_ context.Context, session *Session, notice string) (string, error) {
	cfg := h.productFor(session)
	if cfg == nil {
		return h.formatError(session.Language, "error"), nil
	}

	localAmountCents := toInt64(session.Data["loan_amount_local"])
	localAmount := float64(localAmountCents) / 100
	duration := cfg.DurationDays

	body := Format(session.Language, "loan_confirm_summary", cfg.Currency, localAmount, duration)
	if cfg.OriginationFeeBps > 0 {
		fee := math.Ceil(localAmount * float64(cfg.OriginationFeeBps) / 10_000)
		body = Format(session.Language, "loan_confirm_summary_fee", cfg.Currency, localAmount, duration,
			cfg.Currency, fee, cfg.Currency, localAmount-fee)
	}
	if notice != "" {
		body = notice + "\n" + body
	}
	return "CON " + h.withNavHint(session, "loan_confirm", body), nil
}

//
// # PIN Creation Handlers (Registration Flow)
//

// handlePINCreate validates and temporarily stores a new PIN during registration.
func (h *USSDHandler) handlePINCreate(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	// Validate PIN format/strength before confirming.
	if err := pinPkg.ValidatePIN(input); err != nil {
		return h.conNav(session, "pin_invalid"), nil
	}

	session.Data["new_pin"] = input
	session.CurrentMenu = "pin_confirm"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "pin_confirm")
}

// handlePINConfirm compares the confirmed PIN with the stored value, hashes it,
// and finalises registration by creating the account atomically (user + account
// + PIN in one insert). Security questions and bio are deferred to the account
// menu, so this is the last step of the shortened registration flow.
func (h *USSDHandler) handlePINConfirm(ctx context.Context, session *Session, input string) (string, error) {
	newPIN, _ := session.Data["new_pin"].(string)
	if input != newPIN {
		// Mismatch — go back to creation.
		delete(session.Data, "new_pin")
		session.CurrentMenu = "pin_create"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.conNav(session, "pin_mismatch"), nil
	}

	// Self-heal path: an existing PIN-less user (routed here by the
	// handleInitialRequest guard) is setting a PIN on their account, not
	// registering a new one — so set it directly rather than re-creating.
	if setOnly, _ := session.Data["set_pin_only"].(bool); setOnly {
		if err := h.pinService.SetPIN(ctx, session.UserID, newPIN); err != nil {
			slog.ErrorContext(ctx, "handlePINConfirm: SetPIN (self-heal) failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
			return h.formatError(session.Language, "error"), nil
		}
		delete(session.Data, "new_pin")
		delete(session.Data, "set_pin_only")
		session.CurrentMenu = "main"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.formatResponse(session.Language, "END", "pin_changed"), nil
	}

	hash, err := pinPkg.HashPIN(newPIN)
	if err != nil {
		slog.ErrorContext(ctx, "handlePINConfirm: hash PIN failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	delete(session.Data, "new_pin")
	session.Data["pin_hash"] = hash

	// PIN confirmed — persist the whole account in one atomic call.
	return h.completeRegistration(ctx, session)
}

//
// # Security Question Handlers
//

// handleSecurityQ1Select stores the selected question ID and prompts for answer.
func (h *USSDHandler) handleSecurityQ1Select(ctx context.Context, session *Session, input string) (string, error) {
	qID, err := strconv.Atoi(input)
	if err != nil || qID < 1 || qID > 5 {
		return h.showMenu(session, "security_q1_select")
	}

	session.Data["sq1_id"] = qID
	session.CurrentMenu = "security_q1_answer"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "security_q1_answer")
}

// handleSecurityQ1Answer stores the first answer and shows question 2 selection.
func (h *USSDHandler) handleSecurityQ1Answer(ctx context.Context, session *Session, input string) (string, error) {
	if strings.TrimSpace(input) == "" {
		return h.showMenu(session, "security_q1_answer")
	}

	session.Data["sq1_answer"] = input
	session.CurrentMenu = "security_q2_select"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "security_q2_select")
}

// handleSecurityQ2Select stores the second question ID (must differ from Q1).
func (h *USSDHandler) handleSecurityQ2Select(ctx context.Context, session *Session, input string) (string, error) {
	qID, err := strconv.Atoi(input)
	if err != nil || qID < 1 || qID > 5 {
		return h.showMenu(session, "security_q2_select")
	}

	// Must differ from Q1.
	q1ID := toInt(session.Data["sq1_id"])
	if qID == q1ID {
		return h.showMenu(session, "security_q2_select")
	}

	session.Data["sq2_id"] = qID
	session.CurrentMenu = "security_q2_answer"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "security_q2_answer")
}

// handleSecurityQ2Answer stores both security questions and completes
// registration (or security question update from PIN manager).
func (h *USSDHandler) handleSecurityQ2Answer(ctx context.Context, session *Session, input string) (string, error) {
	if strings.TrimSpace(input) == "" {
		return h.showMenu(session, "security_q2_answer")
	}

	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	q1ID := toInt(session.Data["sq1_id"])
	q1Answer, _ := session.Data["sq1_answer"].(string)
	q2ID := toInt(session.Data["sq2_id"])

	err := h.pinService.SetSecurityQuestions(ctx, session.UserID, []pinPkg.QuestionAnswer{
		{QuestionID: q1ID, Answer: q1Answer},
		{QuestionID: q2ID, Answer: input},
	})
	if err != nil {
		slog.ErrorContext(ctx, "handleSecurityQ2Answer: failed to save security questions", slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	// Clean up transient data. Security-question setup is only ever reached
	// from the account menu (PIN Manager) now — registration no longer chains
	// here — so completion always just ends with success.
	delete(session.Data, "sq1_id")
	delete(session.Data, "sq1_answer")
	delete(session.Data, "sq2_id")
	delete(session.Data, "from_pin_manager")

	session.CurrentMenu = "pin_manager"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}
	return h.formatResponse(session.Language, "END", "security_q_success"), nil
}

//
// # PIN Verification Gate Handlers
//

//
// # PIN Manager Handlers
//

// handlePINManager routes PIN Manager submenu selections.
func (h *USSDHandler) handlePINManager(ctx context.Context, session *Session, input string) (string, error) {
	// Check if account is locked — redirect to recovery.
	if h.pinService != nil {
		locked, _, err := h.pinService.IsLocked(ctx, session.UserID)
		if err == nil && locked {
			session.CurrentMenu = "pin_recovery_national_id"
			if err := h.sessionManager.SaveSession(ctx, session); err != nil {
				return "", sessionSaveErr(session, err)
			}
			return h.showMenu(session, "pin_recovery_national_id")
		}
	}

	switch input {
	case "1": // Change PIN
		session.CurrentMenu = "pin_change_old"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMenu(session, "pin_change_old")
	case "2": // Security Questions
		session.Data["from_pin_manager"] = true
		session.CurrentMenu = "security_q1_select"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMenu(session, "security_q1_select")
	case "0": // Back
		session.CurrentMenu = "my_account"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showAccountMenu(ctx, session)
	default:
		return h.showMenu(session, "pin_manager")
	}
}

// handlePINChangeOld verifies the current PIN before allowing a change.
func (h *USSDHandler) handlePINChangeOld(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	ok, err := h.pinService.VerifyPIN(ctx, session.UserID, input)
	if err != nil {
		if errors.Is(err, pinPkg.ErrAccountLocked) {
			return h.formatLockedMessage(ctx, session), nil
		}
		slog.ErrorContext(ctx, "VerifyPIN system error", slog.String("current_menu", session.CurrentMenu), slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	if !ok {
		remaining := h.getRemainingAttempts(ctx, session.UserID)
		if remaining <= 0 {
			return h.formatLockedMessage(ctx, session), nil
		}
		msg := fmt.Sprintf(GetLocalizedMessage(session.Language, "pin_wrong"), remaining)
		return h.conNavText(session, msg), nil
	}

	session.Data["old_pin"] = input
	session.CurrentMenu = "pin_change_new"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "pin_change_new")
}

// handlePINChangeNew validates the new PIN and prompts for confirmation.
func (h *USSDHandler) handlePINChangeNew(ctx context.Context, session *Session, input string) (string, error) {
	if err := pinPkg.ValidatePIN(input); err != nil {
		return h.conNav(session, "pin_invalid"), nil
	}

	session.Data["new_pin"] = input
	session.CurrentMenu = "pin_change_confirm"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "pin_change_confirm")
}

// handlePINChangeConfirm confirms the new PIN and executes the change.
func (h *USSDHandler) handlePINChangeConfirm(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	newPIN, _ := session.Data["new_pin"].(string)
	if input != newPIN {
		delete(session.Data, "new_pin")
		session.CurrentMenu = "pin_change_new"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.conNav(session, "pin_mismatch"), nil
	}

	oldPIN, _ := session.Data["old_pin"].(string)
	if err := h.pinService.ChangePIN(ctx, session.UserID, oldPIN, newPIN); err != nil {
		slog.ErrorContext(ctx, "handlePINChangeConfirm: ChangePIN failed", slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	delete(session.Data, "old_pin")
	delete(session.Data, "new_pin")

	return h.formatResponse(session.Language, "END", "pin_changed"), nil
}

//
// # PIN Recovery Handlers
//

// handlePINRecoveryNationalID verifies the user's national ID to begin recovery.
func (h *USSDHandler) handlePINRecoveryNationalID(ctx context.Context, session *Session, input string) (string, error) {
	if h.userService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	// Look up user and check national ID matches.
	user, _, err := h.userService.GetUserWithAccounts(ctx, session.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "could not load the user for national ID check", slog.String("user_id", session.UserID), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	var storedNationalID string
	if userMap, ok := user.(map[string]any); ok {
		if v, ok := userMap["national_id"].(string); ok {
			storedNationalID = v
		}
	}

	if storedNationalID == "" || storedNationalID != input {
		return h.formatResponse(session.Language, "END", "recovery_id_wrong"), nil
	}

	// Get user's security question IDs for prompting.
	if h.pinService != nil {
		qIDs, err := h.pinService.GetUserQuestionIDs(ctx, session.UserID)
		if err == nil && len(qIDs) >= 2 {
			session.Data["recovery_q1_id"] = qIDs[0]
			session.Data["recovery_q2_id"] = qIDs[1]
		}
	}

	// Two-tier reset. The national ID has matched and the request physically
	// originates from the registered SIM (the telco authenticates the MSISDN),
	// so possession + knowledge is the baseline factor pair.
	//
	//   - security questions set -> they are REQUIRED (the stronger factor;
	//     the national-ID-only path is closed for that user).
	//   - not set -> proceed straight to a new PIN on this SIM.
	//
	// Refusing a reset here used to strand any
	// user who never completed the (previously unreachable) security-question
	// step — a forgotten PIN meant a permanently unusable account.
	if session.Data["recovery_q1_id"] == nil || session.Data["recovery_q2_id"] == nil {
		session.Data["recovery_no_sq"] = true
		session.CurrentMenu = "pin_recovery_new"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.showMenu(session, "pin_recovery_new")
	}

	session.CurrentMenu = "pin_recovery_q1"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	// Show the specific question text.
	q1ID := toInt(session.Data["recovery_q1_id"])
	qKey := fmt.Sprintf("sq_%d", q1ID)
	qText := GetLocalizedMessage(session.Language, qKey)
	return fmt.Sprintf("CON %s", qText), nil
}

// handlePINRecoveryQ1 verifies the answer to the first security question.
func (h *USSDHandler) handlePINRecoveryQ1(ctx context.Context, session *Session, input string) (string, error) {
	session.Data["recovery_a1"] = input
	session.CurrentMenu = "pin_recovery_q2"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	q2ID := toInt(session.Data["recovery_q2_id"])
	qKey := fmt.Sprintf("sq_%d", q2ID)
	qText := GetLocalizedMessage(session.Language, qKey)
	return fmt.Sprintf("CON %s", qText), nil
}

// handlePINRecoveryQ2 verifies both security answers and proceeds to new PIN.
func (h *USSDHandler) handlePINRecoveryQ2(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	q1ID := toInt(session.Data["recovery_q1_id"])
	a1, _ := session.Data["recovery_a1"].(string)
	q2ID := toInt(session.Data["recovery_q2_id"])

	ok, err := h.pinService.VerifySecurityAnswers(ctx, session.UserID, []pinPkg.QuestionAnswer{
		{QuestionID: q1ID, Answer: a1},
		{QuestionID: q2ID, Answer: input},
	})
	if errors.Is(err, pinPkg.ErrAccountLocked) {
		return h.formatLockedMessage(ctx, session), nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "handlePINRecoveryQ2: VerifySecurityAnswers failed", slog.String("phone_number", phone.Redact(session.PhoneNumber)), slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}
	if !ok {
		return h.formatResponse(session.Language, "END", "recovery_answers_wrong"), nil
	}

	// Answers verified — proceed to new PIN.
	delete(session.Data, "recovery_a1")
	session.CurrentMenu = "pin_recovery_new"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "pin_recovery_new")
}

// handlePINRecoveryNew validates the new PIN during recovery.
func (h *USSDHandler) handlePINRecoveryNew(ctx context.Context, session *Session, input string) (string, error) {
	if err := pinPkg.ValidatePIN(input); err != nil {
		return h.conNav(session, "pin_invalid"), nil
	}

	session.Data["recovery_new_pin"] = input
	session.CurrentMenu = "pin_recovery_confirm"
	if err := h.sessionManager.SaveSession(ctx, session); err != nil {
		return "", sessionSaveErr(session, err)
	}

	return h.showMenu(session, "pin_recovery_confirm")
}

// handlePINRecoveryConfirm confirms and resets the PIN.
func (h *USSDHandler) handlePINRecoveryConfirm(ctx context.Context, session *Session, input string) (string, error) {
	if h.pinService == nil {
		return h.formatError(session.Language, "error"), nil
	}

	newPIN, _ := session.Data["recovery_new_pin"].(string)
	if input != newPIN {
		delete(session.Data, "recovery_new_pin")
		session.CurrentMenu = "pin_recovery_new"
		if err := h.sessionManager.SaveSession(ctx, session); err != nil {
			return "", sessionSaveErr(session, err)
		}
		return h.conNav(session, "pin_mismatch"), nil
	}

	if err := h.pinService.ResetPIN(ctx, session.UserID, newPIN); err != nil {
		slog.ErrorContext(ctx, "handlePINRecoveryConfirm: ResetPIN failed", slog.Any("error", err))
		return h.formatError(session.Language, "error"), nil
	}

	// Clean up recovery data.
	delete(session.Data, "recovery_new_pin")
	delete(session.Data, "recovery_q1_id")
	delete(session.Data, "recovery_q2_id")

	// This reset used only national ID + SIM possession. Nudge the user to add
	// security questions, which closes that weaker path and is the only
	// self-service way to recover if they ever lose this phone.
	noSQ, _ := session.Data["recovery_no_sq"].(bool)
	delete(session.Data, "recovery_no_sq")
	if noSQ {
		return h.formatResponse(session.Language, "END", "recovery_success_add_sq"), nil
	}

	return h.formatResponse(session.Language, "END", "recovery_success"), nil
}

//
// # Helper Methods
//

// showMenu is a generic helper that renders a registered menu by ID.
func (h *USSDHandler) showMenu(session *Session, menuID string) (string, error) {
	menu, err := h.menuRegistry.Get(menuID)
	if err != nil {
		return h.formatError(session.Language, "error"), nil
	}
	return "CON " + h.withNavHint(session, menuID, menu.Render(session.Language)), nil
}

// getRemainingAttempts returns how many PIN attempts the user has left. If the
// PIN service is unavailable or the lookup fails, it returns 0 as a safe
// fallback.
func (h *USSDHandler) getRemainingAttempts(ctx context.Context, userID string) int {
	if h.pinService == nil {
		return 0
	}
	remaining, err := h.pinService.GetRemainingAttempts(ctx, userID)
	if err != nil {
		return 0
	}
	return remaining
}

// formatLockedMessage formats the pin_locked message with the actual lockout expiry time.
func (h *USSDHandler) formatLockedMessage(ctx context.Context, session *Session) string {
	lockedUntil := "a few minutes"
	if h.pinService != nil {
		if locked, until, err := h.pinService.IsLocked(ctx, session.UserID); err == nil && locked {
			remaining := time.Until(until).Round(time.Minute)
			if remaining <= 0 {
				lockedUntil = "less than a minute"
			} else if remaining < time.Hour {
				mins := int(remaining.Minutes())
				if mins == 1 {
					lockedUntil = "1 minute"
				} else {
					lockedUntil = fmt.Sprintf("%d minutes", mins)
				}
			} else {
				lockedUntil = fmt.Sprintf("%d minutes", int(remaining.Minutes()))
			}
		}
	}
	msg := fmt.Sprintf(GetLocalizedMessage(session.Language, "pin_locked"), lockedUntil)
	return "END " + msg
}

// formatResponse formats a response with type prefix
func (h *USSDHandler) formatResponse(language, responseType, message string) string {
	return fmt.Sprintf("%s %s", responseType, GetLocalizedMessage(language, message))
}

// formatError formats an error response
func (h *USSDHandler) formatError(language, errorKey string) string {
	return fmt.Sprintf("END %s", GetLocalizedMessage(language, errorKey))
}

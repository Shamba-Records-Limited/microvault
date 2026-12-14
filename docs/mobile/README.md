# Microvault Mobile

Developer reference for `pkg/mobile`. The mobile-channel surface. This is
where telecom gateways meet the platform: USSD for interactive menu flows
and SMS for outbound notifications and delivery reports.

The package is split by channel:

| Channel | Package | Purpose |
|---|---|---|
| USSD | [`pkg/mobile/ussd`](../../pkg/mobile/ussd) | Interactive menu-driven flow: register, request a loan, pick a payout method, repay, manage PIN. |
| SMS | [`pkg/mobile/sms`](../../pkg/mobile/sms) | Outbound SMS (provider registry + send) and inbound delivery-report callbacks. |

Both channels share the same shape: a **provider interface** declared in the
channel package, a **service** that holds a name → provider registry, and a
**transport adapter** per telecom gateway under `providers/<gateway>/`. The
HTTP controllers live in [`pkg/controllers`](../../pkg/controllers) and the
routes in [`internal/core/pkg/routes`](../../internal/core/pkg/routes).

For the package-level `go doc` surface and the USSD architecture diagram, see
[`pkg/mobile/ussd/README.md`](../../pkg/mobile/ussd/README.md) and
[`pkg/mobile/ussd/doc.go`](../../pkg/mobile/ussd/doc.go). This doc is the
**how-to** view: how a request flows end to end, how to add a provider, and
how the credit module plugs in.

---

## Architecture

```mermaid
flowchart TD
    GW["telecom gateway<br/>Africa's Talking"] -->|HTTP form post| USSDR["/mobile/ussd/:provider"]
    GW -->|HTTP form post| SMSR["/mobile/sms/:provider/delivery"]

    USSDR --> USSDCtrl[controllers.USSDController]
    SMSR --> SMSCtrl[controllers.SMSCallbackController]

    USSDCtrl --> USSDSvc[ussd.USSDService]
    SMSCtrl --> SMSH[sms.DeliveryReportHandler]

    USSDSvc --> USSDProv[ussd.USSDProvider]
    USSDProv --> USSDH[ussd.USSDHandler]

    USSDH --> Ports["port interfaces:<br/>UserService, LoanService,<br/>RateService, PINService"]
    Ports --> Adapters["adapters in pkg/mobile/ussd/adapters<br/>UserServiceAdapter + credit module<br/>LoanServiceAdapter, RateServiceAdapter"]

    SMSH -.->|outbound SMS goes the other way| SMSSvc[sms.SMSService]
    SMSSvc --> SMSProv[SMSProvider interface]
```

Two things to read off the diagram:

- **USSD and SMS are independent channels.** They share the
  provider-registry pattern but not a code path. A request hits one channel's
  controller and never crosses into the other.
- **USSD has ports; SMS does not.** The USSD handler depends on four narrow
  interfaces (`UserService`, `LoanService`, `RateService`, `PINService`) so
  the menu logic stays decoupled from the lending and identity services. SMS
  is a thinner send-and-ingest surface with no domain ports:
  `SMSService` just holds providers and `DeliveryReportHandler` just
  dispatches callbacks.

---

## USSD

### Request lifecycle

1. **Transport in.** The telecom gateway POSTs form-encoded data to
   `/api/v1/mobile/ussd/:provider`. The route is registered in
   [`internal/core/pkg/routes/public_routes.go`](../../internal/core/pkg/routes/public_routes.go);
   the `:provider` URL param selects the transport. `USSDController.HandleCallback`
   first checks the `token` query parameter against `USSD_CALLBACK_TOKEN` in
   constant time and answers `401 END Unauthorized` on a mismatch; an unset
   token rejects every callback. Configure the gateway's callback URL as
   `.../api/v1/mobile/ussd/africastalking?token=<USSD_CALLBACK_TOKEN>`. It then
   reads the form into a `map[string]string` and hands it to
   `ussd.USSDService.HandleRequest`.

2. **Provider resolve + parse.** `USSDService` looks up the named
   `USSDProvider` and calls `ValidateRequest` then `ParseRequest`. The
   provider turns its gateway-specific form fields into a normalized
   `USSDRequest` (session ID, phone, service code, network code, current
   input). For Africa's Talking, the `text` field accumulates every input as
   `input1*input2*input3`; the provider extracts only the last segment as the
   current input.

3. **Session resolve.** `USSDHandler.HandleRequest` calls
   `SessionManager.GetOrCreateSession` against Redis (5-minute TTL). A new
   session starts at the language menu; an existing session resumes at
   `session.CurrentMenu`.

4. **First dial vs. continuation.** Empty input means a fresh dial.
   `handleInitialRequest` calls `UserService.GetUserWithAccounts` and routes
   to registration (unknown number) or the main menu (registered user). On a
   retry with the same session ID the menu is always reset to `main` to
   avoid stale state. A fresh dial also compares the gateway's `serviceCode`
   with `USSD_DIAL_STRING` and raises the `USSD dial string mismatch` ops
   alert once per wrong code, since SMS copy tells borrowers to dial the
   configured code.

5. **Menu dispatch.** `handleMenuInput` looks up `session.CurrentMenu` in the
   `MenuRegistry` and invokes that menu's `MenuHandler` with a `MenuContext`
   (session + input + manager). The handler returns a `MenuResponse`, where
   `MenuTypeContinue` ("CON") keeps the session open and `MenuTypeEnd` ("END")
   releases it.

6. **Side effects.** Handlers call the port interfaces (`LoanService`,
   `PINService`, etc.) for any real work. PII-bearing menus (registration,
   PIN entry, national ID) are listed in `sensitiveMenus` and logged with
   redaction; phone numbers are always redacted in logs.

7. **Transport out.** The handler's string response is wrapped in a
   `USSDResponse` and handed back to the provider's `FormatResponse`, which
   returns the gateway-specific shape (for Africa's Talking, `"CON ..."` or
   `"END ..."`).

### The port interfaces

The handler never imports a concrete service. It programs against four
interfaces declared in [`pkg/mobile/ussd/types.go`](../../pkg/mobile/ussd/types.go):

| Port | Methods | Satisfied by |
|---|---|---|
| `ussd.UserService` | `GetUserWithAccounts`, `RegisterUser` | `adapters.UserServiceAdapter` (in `pkg/mobile/ussd/adapters`) |
| `ussd.LoanService` | `GetUserLoans`, `RequestLoan`, `CheckLoanEligibility`, `GetProductConfig`, `GetRepaymentQuote` | `LoanServiceAdapter` (in the credit module) |
| `ussd.RateService` | `GetExchangeRate` | `RateServiceAdapter` (in the credit module) |
| `ussd.DisbursementQuoter` (optional, on the rate service) | `QuoteDisbursement` | `RateServiceAdapter` with routing on: prices a mobile money loan with the provider that will disburse it and pins that provider on `LoanRequest.RampProvider` |
| `ussd.PINService` | `SetPIN`, `VerifyPIN`, `ChangePIN`, `ResetPIN`, `IsLocked`, `HasPIN`, security-question methods | `pin.Service` (in `pkg/pin`) |

Plus a `contracts.AccountNotifier` for side-effect SMS (registration
confirmations, PIN warnings, lockout notices). Passing `nil` for the notifier
substitutes a no-op. `HandlerDeps.DialString` and `HandlerDeps.Alerts` feed
the dial-string check; a blank dial string disables it.

### Which repayment prompt is offered

A repayment prompt (M-Pesa STK push or Airtel Money push) only reaches a
wallet on the network the borrower is dialing from. The repay menu therefore
reads the session's `networkCode` (`63902` Safaricom, `63903` Airtel) and
offers only the matching prompt; on another Kenyan network it offers none.
The paybill is always listed. When the gateway sends no usable code, the
number's prefix allocation orders the prompts but hides neither, since
ported numbers keep their old prefix. See [Airtel Money](../airtel/README.md).

### Pilot access gate

While `ENABLE_PILOT_ACCESS_GATE` is on, `HandlerDeps.PilotGate` (a
[`pilot.Gate`](../../pkg/pilot/pilot.go) over the `pilot_users` table) limits
the service to approved people. A person is approved by **phone number and
national ID**; the name is only used to greet them in the invite SMS.

| Point | Check | On failure |
|---|---|---|
| First dial, unregistered number | Phone has an active row | END `pilot_closed` |
| National ID step, before the "already registered" check | ID matches the row for this phone | CON `pilot_id_mismatch`; END after 2 misses |
| `completeRegistration` | Phone and ID still match | END `pilot_closed`, no account created |
| First dial, registered user | Their current phone and ID match an active row | END `pilot_suspended` |

A failed lookup ends the session rather than letting the number through.
A new SIM has to be approved too: list the new number with the same national
ID and the borrower recovers onto it through the usual `recover_offer` flow.
Revoking acts on every row sharing the national ID, and the credit module
refuses loans to a revoked borrower as well; repayments are always accepted.
`nil` (the gate off) skips every check. The list is managed with
`pilot-users` in the credit module (`make pilot-*`).

### PIN and recovery attempts

Wrong PINs and wrong security answers share one counter on the user row.
`pin.Service` claims each attempt with a single `UPDATE ... RETURNING`
(`UserRepository.ClaimPINAttempt`) **before** comparing, so concurrent
guesses cannot read the same count, and the update that reaches
`pin.MaxPINAttempts` also sets `pin_locked_until` for `PIN_LOCKOUT_SECONDS`
(default 15 minutes). A correct PIN or a correct
pair of answers resets it (`ResetPINAttempts`). While locked, PIN entry and
both recovery flows (SIM recovery and PIN recovery) answer with the lockout
message instead of checking anything.

### Adding a USSD transport

A new telecom gateway (e.g. a second aggregator alongside Africa's Talking)
is one package and one registration call.

**1.** Create `pkg/mobile/ussd/providers/<gateway>/adapter.go` and implement
[`ussd.USSDProvider`](../../pkg/mobile/ussd/types.go):

```go
package mygateway

import (
    "context"
    "github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd"
)

type GatewayUSSDAdapter struct { /* config, http client, … */ }

func NewGatewayUSSDAdapter(/* cfg */) *GatewayUSSDAdapter { /* … */ }

// Compile-time check.
var _ ussd.USSDProvider = (*GatewayUSSDAdapter)(nil)

func (a *GatewayUSSDAdapter) ValidateRequest(ctx context.Context, data map[string]string) error {
    // reject missing required fields, bad phone format, etc.
}

func (a *GatewayUSSDAdapter) ParseRequest(ctx context.Context, data map[string]string) (*ussd.USSDRequest, error) {
    // turn the gateway's form fields into a normalized USSDRequest.
    // USSDRequest.Input must be the *current* input only, strip any
    // accumulated history the gateway echoes back.
}

func (a *GatewayUSSDAdapter) FormatResponse(ctx context.Context, response *ussd.USSDResponse) (any, error) {
    // turn the normalized CON/END response into the gateway's expected shape.
}

func (a *GatewayUSSDAdapter) GetProviderName() string { return "mygateway" }
```

**2.** Register it at boot in `cmd/credit/main.go` (or `cmd/microvault/main.go`
if you're running the core binary standalone):

```go
ussdService.RegisterProvider("mygateway", mygateway.NewGatewayUSSDAdapter(/* cfg */))
```

**3.** Point the gateway at `POST /api/v1/mobile/ussd/mygateway`. The route
already exists. The `:provider` param is what selects the transport. No
route file changes.

The key thing to get right is `ParseRequest`: USSD gateways differ in how
they echo accumulated input, and the handler expects `USSDRequest.Input` to
be only the current keystroke. Africa's Talking accumulates as
`input1*input2*input3`; your gateway may send only the latest input, or a
different delimiter, or a session continuation flag. Normalize to the last
input in `ParseRequest`.

---

## SMS

SMS is two half-channels bolted into one package: **outbound send** (the
service calls a provider) and **inbound delivery reports** (the provider
calls a webhook).

### Outbound: sending SMS

```go
smsSvc := sms.NewSMSService()
smsSvc.RegisterProvider("africastalking", atAdapter)

resp, err := smsSvc.GetProvider("africastalking").SendSMS(ctx, sms.SMSRequest{
    To:      "2547XXXXXXXX",
    Message: "Your loan of KES 500 has been disbursed.",
    From:    "SHAMBA", // sender ID; resolved from config
})
```

`SMSService` is a name → `SMSProvider` registry. `SMSRequest` carries the
recipient list (`To` for one, `ToMultiple` for bulk), message body, sender
ID, and a typed `ProviderOptions` map for provider-specific extras. The
response is `SMSResponse`: the raw `ProviderData` plus one `Recipient` per
number with the gateway's message ID, status code and cost.

The platform doesn't call `SMSService` directly from handlers. It goes
through `pkg/notifications`, which wraps an `SMSProvider` in a
`Notifier` (`SMSNotifier`, `SMSLoanNotifier`, `SMSAccountNotifier`) so that
domain code depends on `contracts.Notifier` / `contracts.AccountNotifier`
and stays ignorant of SMS as a transport.

Every send is a `notifications.Message` with a `Kind` (`loan.disbursed`,
`account.pilot_invite`, `credit.<event>`) and a `Ref` (the loan or user ID).
Built with `WithSendRecorder(sms.Log, "africastalking")`, `SMSNotifier`
records each send in `sms_messages`: the gateway's message ID, the number,
kind, ref and status (`Submitted`, `Rejected` with the gateway's reason, or
`SendFailed` when the request itself failed). The body is never stored. A
rejected recipient is returned as `notifications.ErrRejected`.

### Inbound: delivery reports

When a provider delivers (or fails to deliver) a message, it POSTs to
`/api/v1/mobile/sms/:provider/delivery`. The route lands in
`SMSCallbackController.HandleDeliveryReport`, which first checks the `token`
query parameter against `SMS_CALLBACK_TOKEN` in constant time and answers
`401` on a mismatch; an unset token rejects every report. Configure the
gateway's delivery-report URL as
`.../api/v1/mobile/sms/africastalking/delivery?token=<SMS_CALLBACK_TOKEN>`.
It then reads the body with the provider's `sms.ReportParser` (registered with
`controllers.WithReportParser`; Africa's Talking's form-encoded
`sms.ParseFormReport` is the default) into an `sms.DeliveryReport`
(message ID, status, phone, network, failure reason) and hands it to
`sms.DeliveryReportHandler.HandleReport`. A parser that returns
`sms.ErrReportUnauthenticated` gets a `401`; any other parse error a `400`.

By default the handler logs each report as a structured `slog` entry with the
phone number redacted. The services build it with `sms.WithLog`, which also
moves the matching `sms_messages` row to the reported status. A row in a
final status (`Success`, `Failed`, `Rejected`, `Expired`, `SendFailed`) is
never overwritten by a late report. `sms.WithReportHandler` replaces the sink
entirely.

### Adding an SMS transport

**1.** Create `pkg/mobile/sms/providers/<gateway>/adapter.go` and implement
[`sms.SMSProvider`](../../pkg/mobile/sms/service.go):

```go
package mygateway

import (
    "context"
    "github.com/Shamba-Records-Limited/microvault/pkg/mobile/sms"
)

type GatewaySMSAdapter struct { /* http client, credentials, … */ }

func NewGatewaySMSAdapter(/* cfg */) *GatewaySMSAdapter { /* … */ }

var _ sms.SMSProvider = (*GatewaySMSAdapter)(nil)

func (a *GatewaySMSAdapter) SendSMS(ctx context.Context, req sms.SMSRequest) (sms.SMSResponse, error) {
    // POST to the gateway, parse the response, return sms.SMSResponse{ProviderData: ...}
}

func (a *GatewaySMSAdapter) SendSingleSMS(ctx context.Context, to, message, from string) (sms.SMSResponse, error) {
    return a.SendSMS(ctx, sms.SMSRequest{To: to, Message: message, From: from})
}

func (a *GatewaySMSAdapter) SendBulkSMS(ctx context.Context, to []string, message, from string) (sms.SMSResponse, error) {
    return a.SendSMS(ctx, sms.SMSRequest{ToMultiple: to, Message: message, From: from})
}
```

**2.** Register it at boot:

```go
smsSvc.RegisterProvider("mygateway", mygateway.NewGatewaySMSAdapter(/* cfg */))
```

**3.** For delivery reports, point the gateway at
`POST /api/v1/mobile/sms/mygateway/delivery?token=<SMS_CALLBACK_TOKEN>`. The
route already exists. If the gateway posts anything other than Africa's
Talking's form fields, write an `sms.ReportParser` that maps its body onto
`DeliveryReport` (statuses in the `Success`/`Failed`/`Rejected`/`Expired`/`Sent`
vocabulary the log and portal read) and register it with
`controllers.WithReportParser("mygateway", parser)`.

---

## Choosing a gateway: Africa's Talking or Mobile Sasa

`SMS_PROVIDER` picks the gateway outbound SMS go through: `africastalking`
(the default) or `mobilesasa`. Both adapters are registered at boot; the
notifier sends through the chosen one and records sends under its name.
USSD needs no switch: both USSD adapters are always registered, and the
gateway's callback URL (`/api/v1/mobile/ussd/africastalking` or
`/api/v1/mobile/ussd/mobilesasa`) decides which one reads the step.

| Variable | Needed for | Purpose |
| --- | --- | --- |
| `SMS_PROVIDER` | always | `africastalking` or `mobilesasa` |
| `MOBILESASA_API_TOKEN` | `mobilesasa` | `mbs_` token with the send-messages scope |
| `MOBILESASA_SENDER_ID` | `mobilesasa` | Approved sender name (case-sensitive) |
| `MOBILESASA_CALLBACK_URL` | optional | Sent with every message: `https://<core>/api/v1/mobile/sms/mobilesasa/delivery?token=<SMS_CALLBACK_TOKEN>`; https only, at most 255 characters |
| `MOBILESASA_WEBHOOK_SECRET` | recommended | The team's webhook secret; when set, delivery reports and USSD steps must also carry a valid `X-MobileSasa-Signature` |
| `MOBILESASA_BASE_URL` | optional | API host override (https) |
| `MOBILESASA_HTTP_TIMEOUT` | optional | Seconds per send; 30 by default |

`pkg/mobile/mobilesasa` holds the gateway contract: the v1/v2 send client,
response codes, the signature `Verifier`, the delivery-report body, and two
normalisers the adapters use:

- `MobileNetworkCode` turns the gateway's network names and its USSD
  `networkCode` digits (`1` Safaricom, `2` Airtel, `3` Telkom, `4` Equitel)
  into the MCC+MNC codes the USSD network mapper expects (`63902`, …).
- `USSDServiceCode` strips the subscriber input the gateway splices into
  `serviceCode` (`*657*45*1*2500#` → `*657*45#`), so the dial-string check
  sees the code the subscriber dialled.

Behaviour worth knowing:

- Each recipient is sent as its own v2 request with a fresh tracking ID, so
  every number gets its own message ID in `sms_messages`. A send is retried
  only when the gateway refused it unprocessed (`429`) or the connection was
  never made; a timeout after the request went out is not retried, as the
  message may already be queued.
- A refused message (no balance, unknown sender, invalid phone, the daily
  duplicate block) comes back as a rejected recipient with the gateway's
  message and code as the reason. A bad token or missing scope fails the
  whole send.
- `cost` in `sms_messages` is the number of parts billed (`1 part`), not KES.
- Delivery statuses map onto the log's vocabulary: `Delivered` → `Success`,
  `Unreachable` → `Failed` with the carrier's reason, the rest unchanged. A
  recipient that arrives as a SHA-256 hash leaves the phone number blank.
- The gateway has no sandbox. Sends from a trial account reach only the
  account owner's number.

---

## How the credit module wires in

The USSD handler's `LoanService` and `RateService` ports are **not**
satisfied inside `pkg/mobile/`. They're satisfied by the credit module, a
separate binary (`cmd/credit`) that depends on `pkg/mobile/ussd` and supplies
the adapters. This keeps the lending logic out of the core platform module
while letting the USSD flow drive loan requests.

The wiring happens in `cmd/credit/main.go` and is the reason that binary
exists separately from `cmd/microvault`:

```mermaid
flowchart TD
    Main["cmd/credit/main.go"]

    Main --> UA["ussdadapters.NewUserServiceAdapter"]
    Main --> YC["ussdadapters.NewYellowCardOffRampAdapter"]
    Main --> MG["ussdadapters.NewMoneyGramOffRampAdapter"]
    Main --> ST["ussdadapters.NewStellarTreasuryTransfer"]

    YC --> Reg["offramp.Registry"]
    MG --> Reg
    ST --> Reg

    Main --> LA["adapters.NewLoanServiceAdapter<br/>loanSvc, stellarSvc, offRampRegistry,<br/>loanNotifier, txnSvc, ..."]
    Main --> RA["adapters.NewRateServiceAdapter<br/>ycOffRamp"]

    UA -->|satisfies| US["ussd.UserService"]
    LA -->|satisfies| LS["ussd.LoanService"]
    RA -->|satisfies| RS["ussd.RateService"]
    Reg -. "consumed by" .-> LA

    Main --> H["ussd.NewUSSDHandler<br/>sessionMgr, menuRegistry,<br/>userAdapter, loanAdapter, rateSvc,<br/>pinService, accountNotifier"]
    US --> H
    LS --> H
    RS --> H
```

Three things to notice:

1. **The off-ramp adapters live in `pkg/mobile/ussd/adapters/`** (in the
   core module) because they're USSD-channel glue, they translate between
   the USSD loan request shape and the `offramp.Provider` contract. But they
   implement `offramp.Provider` (the payment contract), **not** `ussd.LoanService`.
   They're registered in the `offramp.Registry` and consumed by the credit
   module's `LoanServiceAdapter` through that registry. See
   [`pkg/payment/README.md`](../../pkg/payment/README.md) for the contract.

2. **`LoanServiceAdapter` is the orchestrator.** It's the credit module's
   `ussd.LoanService` implementation. `RequestLoan` runs the full disbursement
   cycle: eligibility → create → approve → vault borrow → off-ramp → notify.
   It depends on `offramp.Provider` (just `Initiate`), not on any specific
   provider's concrete type.

3. **`RateServiceAdapter` wraps an `offramp.Quoter`.** The USSD pre-loan rate
   display needs a live FX quote; the credit module points the rate adapter
   at the YellowCard off-ramp adapter (which implements `offramp.Quoter`).
   MoneyGram's FX cascade is consumed inside `LoanServiceAdapter`, not here.

The core binary (`cmd/microvault`) passes `nil` for `loanService` and
`rateService`. The USSD flow runs but loan/repay screens are unreachable.
The credit binary (`cmd/credit`) supplies the real adapters. This is why the
two binaries exist: the core module owns the platform (identity, accounts,
Stellar, mobile transports); the credit module owns lending and wires the
loan surface into the USSD handler.

---

## Conventions

- **Phone numbers are redacted in logs.** `redactPhone` (in both `ussd` and
  `sms`) masks the middle digits; USSD goes further and lists
  PII-bearing menus in `sensitiveMenus` so their input is never logged
  verbatim.
- **Provider selection is by name, not by type.** Both `USSDService` and
  `SMSService` hold a `map[string]Provider`; the HTTP route's `:provider`
  param is the lookup key. Adding a provider never touches a route file.
- **Sessions are Redis-backed with a 5-minute TTL.** The TTL is configurable
  via `NewSessionManager`'s `sessionDuration` arg; pass `0` for the default.
- **The menu graph is registered once at boot.** `StandardLoanMenuPreset`
  wires the full registration / loan / repay / PIN / security-question flow.
  Adding a screen means extending the preset and writing a handler method on
  `USSDHandler`; see [`pkg/mobile/ussd/README.md`](../../pkg/mobile/ussd/README.md)
  for the file map.

## Related docs

- [`pkg/mobile/ussd/README.md`](../../pkg/mobile/ussd/README.md), the USSD
  architecture diagram, request lifecycle, and file/subpackage map.
- [`pkg/mobile/ussd/doc.go`](../../pkg/mobile/ussd/doc.go), the `go doc`
  surface for the USSD package.
- [`pkg/mobile/sms/doc.go`](../../pkg/mobile/sms/doc.go), the `go doc`
  surface for the SMS package.
- [`pkg/payment/README.md`](../../pkg/payment/README.md), the off-ramp
  contract the USSD adapters implement.
- [`pkg/pin/doc.go`](../../pkg/pin/doc.go). The PIN service that satisfies
  `ussd.PINService`.
- [`docs/offramp/README.md`](../offramp/README.md), the off-ramp area doc
  (settlement modes, webhook state machine, provider overrides).

The general rules for contributing (branches, commits, lint, the CLA) are in [CONTRIBUTING.md](../../CONTRIBUTING.md).

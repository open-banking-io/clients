package openbanking

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Version is the released version of this client. It should track the release tag.
const Version = "2.1.0"

// Client is a decrypting client for the open-banking.io API. Authenticates with an API key
// (X-Api-Key) and decrypts the zero-knowledge data envelopes locally with the exported private key.
type Client struct {
	baseURL    string
	apiKey     string
	keys       keys
	user       string // whose data the key file is for; "" when unknown
	httpClient *http.Client
}

// New builds a client from an API base url, API key, and base64 PKCS#8 encryption private key.
// A nil httpClient builds an *http.Client with a 30s timeout.
func New(apiBaseURL, apiKey, privateKeyPKCS8B64 string, httpClient *http.Client) (*Client, error) {
	if strings.TrimSpace(apiBaseURL) == "" {
		return nil, fmt.Errorf("apiBaseUrl is required")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("apiKey is required")
	}
	if strings.TrimSpace(privateKeyPKCS8B64) == "" {
		return nil, fmt.Errorf("privateKeyPkcs8 is required")
	}
	k, err := loadKeys(privateKeyPKCS8B64, "")
	if err != nil {
		return nil, err
	}
	return newClient(apiBaseURL, apiKey, k, httpClient), nil
}

func newClient(apiBaseURL, apiKey string, k keys, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		baseURL:    strings.TrimRight(apiBaseURL, "/"),
		apiKey:     apiKey,
		keys:       k,
		httpClient: httpClient,
	}
}

// optionState holds the mutable HTTP client an Option chain builds up. Options are applied in
// the order the caller passed them, each mutating this state, so last-applied wins across all
// option types.
type optionState struct {
	client *http.Client
}

// ensure returns the current *http.Client, lazily creating the same 30s-timeout default as New
// when no WithHTTPClient has been applied yet.
func (s *optionState) ensure() *http.Client {
	if s.client == nil {
		s.client = &http.Client{Timeout: 30 * time.Second}
	}
	return s.client
}

// Option configures a Client built via NewWithOptions. Options are applied in the order given,
// each mutating the in-progress HTTP client, so the last option to set a given field wins.
type Option func(*optionState)

// WithHTTPClient supplies a fully-configured *http.Client for the SDK to use. This gives the
// caller complete control over transport, timeout, redirects, and cookie handling. Applying it
// replaces the in-progress client outright — so a WithTransport / WithTimeout that comes AFTER
// it mutates this client, while one that came BEFORE it is discarded (last-wins). A nil client
// is ignored.
func WithHTTPClient(hc *http.Client) Option {
	return func(s *optionState) {
		if hc != nil {
			s.client = hc
		}
	}
}

// WithTransport sets the http.RoundTripper on the in-progress *http.Client (the current
// WithHTTPClient client, or the 30s-timeout default if none has been applied yet). Use this to
// plug in a proxy, custom CA / mTLS, or connection-pooling transport.
func WithTransport(rt http.RoundTripper) Option {
	return func(s *optionState) {
		s.ensure().Transport = rt
	}
}

// WithTimeout sets the Timeout on the in-progress *http.Client (the current WithHTTPClient
// client, or the 30s-timeout default if none has been applied yet).
func WithTimeout(d time.Duration) Option {
	return func(s *optionState) {
		s.ensure().Timeout = d
	}
}

// NewWithOptions builds a client like New, but accepts functional options for HTTP behavior.
// It is additive to New: with no options it behaves identically, defaulting to an
// &http.Client{Timeout: 30 * time.Second}.
//
// Options are applied in the order given, each mutating the in-progress *http.Client, so the
// last option to set a given field wins across all option types. For example
// WithTransport(rt), WithHTTPClient(hc) yields hc unchanged (the later WithHTTPClient discards
// the earlier transport), whereas WithHTTPClient(hc), WithTransport(rt) yields hc with rt.
func NewWithOptions(apiBaseURL, apiKey, privateKeyPKCS8B64 string, opts ...Option) (*Client, error) {
	var state optionState
	for _, opt := range opts {
		if opt != nil {
			opt(&state)
		}
	}

	httpClient := state.client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	return New(apiBaseURL, apiKey, privateKeyPKCS8B64, httpClient)
}

// NewPublic builds a client for operations that do not decrypt data — listing banks
// (ListBanks), starting authorizations (StartAuthorization), and listing connections
// (GetConnections). It needs no encryption key; the decrypting methods (GetAccounts,
// GetTransactions, Sync, SyncAll) return an error on a client built this way.
func NewPublic(apiBaseURL, apiKey string, httpClient *http.Client) (*Client, error) {
	if strings.TrimSpace(apiBaseURL) == "" {
		return nil, fmt.Errorf("apiBaseUrl is required")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("apiKey is required")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		baseURL:    strings.TrimRight(apiBaseURL, "/"),
		apiKey:     apiKey,
		httpClient: httpClient,
	}, nil
}

// FromCredentials builds a client from a credentials-bundle JSON string or a path to a bundle file.
func FromCredentials(pathOrJSON string, httpClient *http.Client) (*Client, error) {
	raw := pathOrJSON
	if !strings.HasPrefix(strings.TrimSpace(pathOrJSON), "{") {
		// The caller deliberately supplies the path to their own credentials bundle.
		data, err := os.ReadFile(pathOrJSON) // #nosec G304 -- caller-provided credentials path by design
		if err != nil {
			return nil, fmt.Errorf("could not read credentials file: %w", err)
		}
		raw = string(data)
	}
	var bundle CredentialsBundle
	if err := json.Unmarshal([]byte(raw), &bundle); err != nil {
		return nil, fmt.Errorf("could not parse the credentials bundle: %w", err)
	}
	return FromBundle(bundle, httpClient)
}

// FromBundle builds a client from an already-parsed credentials bundle.
func FromBundle(bundle CredentialsBundle, httpClient *http.Client) (*Client, error) {
	if strings.TrimSpace(bundle.APIKey) == "" {
		return nil, fmt.Errorf("the credentials bundle has no apiKey")
	}
	if strings.TrimSpace(bundle.EncryptionKey.PrivateKey+bundle.EncryptionKeyV3) == "" {
		return nil, fmt.Errorf("the credentials bundle has no encryption private key")
	}
	if strings.TrimSpace(bundle.APIBaseURL) == "" {
		return nil, fmt.Errorf("apiBaseUrl is required")
	}
	k, err := loadKeys(bundle.EncryptionKey.PrivateKey, bundle.EncryptionKeyV3)
	if err != nil {
		return nil, err
	}
	c := newClient(bundle.APIBaseURL, bundle.APIKey, k, httpClient)
	c.user = bundle.User
	return c, nil
}

var errIncompleteV3 = errors.New("invalid v3 envelope: a required field is missing")

// errNoKey is returned by the decrypting methods when the client was built without an encryption
// key (see NewPublic).
func (c *Client) requireKey() error {
	if c.keys == (keys{}) {
		return fmt.Errorf("this client has no encryption key; build it from a credentials bundle to decrypt data")
	}
	return nil
}

// GetAccounts lists the user's accounts with all sensitive fields decrypted.
func (c *Client) GetAccounts() ([]Account, error) {
	if err := c.requireKey(); err != nil {
		return nil, err
	}
	wires, err := c.getAccountWires()
	if err != nil {
		return nil, err
	}
	accounts := make([]Account, 0, len(wires))
	for i := range wires {
		a, err := c.mapAccount(&wires[i])
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	return accounts, nil
}

// GetTransactions returns a page of an account's statement, newest first, with decrypted fields.
func (c *Client) GetTransactions(accountID string, query TransactionQuery) (TransactionPage, error) {
	if err := c.requireKey(); err != nil {
		return TransactionPage{}, err
	}
	params := url.Values{}
	if query.From != "" {
		params.Set("from", query.From)
	}
	if query.To != "" {
		params.Set("to", query.To)
	}
	if query.Limit != nil {
		params.Set("limit", strconv.Itoa(*query.Limit))
	}
	if query.Offset != nil {
		params.Set("offset", strconv.Itoa(*query.Offset))
	}
	path := "/api/accounts/" + url.PathEscape(accountID) + "/transactions"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}

	var page transactionPageWire
	if err := c.getJSON(path, &page); err != nil {
		return TransactionPage{}, err
	}
	items, err := c.mapTransactions(typeTransaction, accountID, page.Items)
	if err != nil {
		return TransactionPage{}, err
	}
	upcoming, err := c.mapTransactions(typeUpcoming, accountID, page.Upcoming)
	if err != nil {
		return TransactionPage{}, err
	}
	return TransactionPage{Items: items, Total: page.Total, Upcoming: upcoming, UpcomingAsOf: page.UpcomingAsOf}, nil
}

func (c *Client) mapTransactions(kind envelopeType, accountID string, wires []transactionWire) ([]Transaction, error) {
	txs := make([]Transaction, 0, len(wires))
	for i := range wires {
		t, err := c.mapTransaction(kind, accountID, &wires[i])
		if err != nil {
			return nil, err
		}
		txs = append(txs, t)
	}
	return txs, nil
}

// GetConnections lists the user's bank connections.
func (c *Client) GetConnections() ([]Connection, error) {
	var wires []connectionWire
	if err := c.getJSON("/api/connections", &wires); err != nil {
		return nil, err
	}
	conns := make([]Connection, 0, len(wires))
	now := time.Now()
	for _, w := range wires {
		conns = append(conns, connectionFrom(w, now))
	}
	return conns, nil
}

// ListBanks lists the banks (ASPSPs) available for connection in a country (e.g. "DK").
func (c *Client) ListBanks(country string) ([]Bank, error) {
	path := "/api/aspsps"
	if country != "" {
		path += "?country=" + url.QueryEscape(country)
	}
	var wires []bankWire
	if err := c.getJSON(path, &wires); err != nil {
		return nil, err
	}
	banks := make([]Bank, 0, len(wires))
	for _, w := range wires {
		banks = append(banks, Bank(w))
	}
	return banks, nil
}

// StartAuthorization starts a bank-authorization (consent) flow and returns the consent URL the
// user must open in a browser to grant access. The bank's callback completes the flow server-side.
func (c *Client) StartAuthorization(req AuthorizationRequest) (string, error) {
	body := map[string]any{"country": req.Country, "aspspName": req.AspspName}
	if req.PsuType != "" {
		body["psuType"] = req.PsuType
	}
	var out authorizationURLWire
	if err := c.postJSON("/api/authorizations", body, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// Sync triggers an online sync of one account: decrypts that account's Enable Banking uid and posts
// it, so the service can fetch fresh data without ever holding the uid in plaintext.
//
// A refusal is a *SyncError. A uid a renewal replaced (uid_outdated) is re-read and retried once.
func (c *Client) Sync(accountID string) (SyncResult, error) {
	return c.SyncWithOptions(accountID, SyncOptions{})
}

// SyncWithOptions is Sync with forwarded request details; see PsuHeaders.
func (c *Client) SyncWithOptions(accountID string, opts SyncOptions) (SyncResult, error) {
	result, err := c.syncOnce(accountID, opts)
	if isUidOutdated(err) {
		return c.syncOnce(accountID, opts)
	}
	return result, err
}

func (c *Client) syncOnce(accountID string, opts SyncOptions) (SyncResult, error) {
	if err := c.requireKey(); err != nil {
		return SyncResult{}, err
	}
	wires, err := c.getAccountWires()
	if err != nil {
		return SyncResult{}, err
	}
	var account *accountWire
	for i := range wires {
		if wires[i].ID == accountID {
			account = &wires[i]
			break
		}
	}
	if account == nil {
		return SyncResult{}, fmt.Errorf("account %s not found", accountID)
	}
	uid := ""
	if !account.NeedsReconnect {
		if uid, err = c.decryptUid(account); err != nil {
			return SyncResult{}, err
		}
	}
	if uid == "" {
		return SyncResult{}, &SyncError{
			Status:  http.StatusConflict,
			Reason:  ReasonReconnectNeeded,
			message: "account has no active session (reconnect required) — cannot sync",
		}
	}

	var result syncResultWire
	if err := c.postJSONWithHeaders("/api/accounts/"+url.PathEscape(accountID)+"/sync",
		map[string]any{"uid": uid}, opts.headers(), &result); err != nil {
		return SyncResult{}, err
	}
	return SyncResult(result), nil
}

// SyncAll triggers an online sync of every account that has an active session. Per-account refusals
// are in Failures, and so is every account whose consent needs renewing (reconnect_needed, never
// sent); accounts answering uid_outdated are re-read and retried once.
func (c *Client) SyncAll() (SyncAllResult, error) {
	return c.SyncAllWithOptions(SyncOptions{})
}

// SyncAllWithOptions is SyncAll with forwarded request details; see PsuHeaders.
func (c *Client) SyncAllWithOptions(opts SyncOptions) (SyncAllResult, error) {
	if err := c.requireKey(); err != nil {
		return SyncAllResult{}, err
	}
	items, lapsed, err := c.syncItems()
	if err != nil {
		return SyncAllResult{}, err
	}
	first, err := c.postSyncAll(items, opts)
	if err != nil {
		return SyncAllResult{}, err
	}
	first.Failures = append(first.Failures, lapsed...)

	outdated := map[string]bool{}
	for _, f := range first.Failures {
		if f.Reason == ReasonUidOutdated {
			outdated[f.AccountID] = true
		}
	}
	if len(outdated) == 0 {
		return first, nil
	}
	fresh, lapsedNow, err := c.syncItems()
	if err != nil {
		return SyncAllResult{}, err
	}
	settled := map[string]bool{}
	retry := make([]map[string]string, 0, len(outdated))
	for _, item := range fresh {
		if outdated[item["accountId"]] {
			retry = append(retry, item)
			settled[item["accountId"]] = true
		}
	}
	nowLapsed := make([]SyncFailure, 0)
	for _, f := range lapsedNow {
		if outdated[f.AccountID] {
			nowLapsed = append(nowLapsed, f)
			settled[f.AccountID] = true
		}
	}
	failures := make([]SyncFailure, 0, len(first.Failures))
	for _, f := range first.Failures {
		if !settled[f.AccountID] {
			failures = append(failures, f)
		}
	}
	failures = append(failures, nowLapsed...)
	if len(retry) == 0 {
		first.Failures = failures
		return first, nil
	}
	second, err := c.postSyncAll(retry, opts)
	if err != nil {
		return SyncAllResult{}, err
	}
	return SyncAllResult{
		Accounts:        first.Accounts + second.Accounts,
		NewTransactions: first.NewTransactions + second.NewTransactions,
		Failures:        append(failures, second.Failures...),
	}, nil
}

func (c *Client) syncItems() ([]map[string]string, []SyncFailure, error) {
	wires, err := c.getAccountWires()
	if err != nil {
		return nil, nil, err
	}
	items := make([]map[string]string, 0, len(wires))
	var lapsed []SyncFailure
	for i := range wires {
		if wires[i].NeedsReconnect {
			lapsed = append(lapsed, SyncFailure{AccountID: wires[i].ID, Reason: ReasonReconnectNeeded})
			continue
		}
		uid, err := c.decryptUid(&wires[i])
		if err != nil {
			return nil, nil, err
		}
		if uid != "" {
			items = append(items, map[string]string{"accountId": wires[i].ID, "uid": uid})
		}
	}
	return items, lapsed, nil
}

func (c *Client) postSyncAll(items []map[string]string, opts SyncOptions) (SyncAllResult, error) {
	if len(items) == 0 {
		return SyncAllResult{Failures: []SyncFailure{}}, nil
	}
	var result syncAllResultWire
	if err := c.postJSONWithHeaders("/api/sync", map[string]any{"items": items}, opts.headers(), &result); err != nil {
		return SyncAllResult{}, err
	}
	failures := make([]SyncFailure, 0, len(result.Failures))
	for _, f := range result.Failures {
		failures = append(failures, SyncFailure{AccountID: f.AccountID, Reason: f.Reason, BankErrorCode: f.BankErrorCode})
	}
	return SyncAllResult{Accounts: result.Accounts, NewTransactions: result.NewTransactions, Failures: failures}, nil
}

// ---- internals ----

func (c *Client) getAccountWires() ([]accountWire, error) {
	var wires []accountWire
	if err := c.getJSON("/api/accounts", &wires); err != nil {
		return nil, err
	}
	return wires, nil
}

func (c *Client) decryptUid(a *accountWire) (string, error) {
	var dec uidEnc
	sealedV3, err := c.keys.decryptTo(typeUid, a.ID, a.UidEnc, &dec)
	if err != nil {
		return "", err
	}
	if sealedV3 {
		if _, err := c.openAccount(a); err != nil {
			return "", err
		}
	}
	return dec.Uid, nil
}

// openAccount refuses a v3 account of another user: a Connect partner's key opens all its customers.
func (c *Client) openAccount(a *accountWire) (accountEnc, error) {
	var acc accountEnc
	sealedV3, err := c.keys.decryptTo(typeAccount, a.ID, a.Enc, &acc)
	if err != nil {
		return accountEnc{}, err
	}
	if sealedV3 && c.user != "" && acc.User != c.user {
		return accountEnc{}, fmt.Errorf("account %s belongs to another user", a.ID)
	}
	return acc, nil
}

func (c *Client) mapAccount(a *accountWire) (Account, error) {
	acc, err := c.openAccount(a)
	if err != nil {
		return Account{}, err
	}
	var name displayNameEnc
	if _, err := c.keys.decryptTo(typeDisplayName, a.ID, a.DisplayNameEnc, &name); err != nil {
		return Account{}, err
	}

	balances := make([]Balance, 0, len(a.Balances))
	for _, b := range a.Balances {
		var dec balanceEnc
		sealedV3, err := c.keys.decryptTo(typeBalance, a.ID, b.Enc, &dec)
		if err != nil {
			return Account{}, err
		}
		if sealedV3 {
			if dec.Amount == "" || dec.BalanceType == "" || dec.Currency == "" {
				return Account{}, errIncompleteV3
			}
			b.Type, b.Currency = dec.BalanceType, dec.Currency
		}
		amount := dec.Amount
		if amount == "" {
			amount = "0"
		}
		balances = append(balances, Balance{
			Type:          b.Type,
			Name:          dec.Name,
			Amount:        amount,
			Currency:      b.Currency,
			ReferenceDate: b.ReferenceDate,
		})
	}

	return Account{
		ID:             a.ID,
		AspspName:      a.AspspName,
		AspspCountry:   a.AspspCountry,
		Currency:       a.Currency,
		AccountType:    a.AccountType,
		Bic:            a.Bic,
		NeedsReconnect: a.NeedsReconnect,
		Iban:           acc.Iban,
		Bban:           acc.Bban,
		OwnerName:      acc.OwnerName,
		AccountName:    acc.AccountName,
		Product:        acc.Product,
		DisplayName:    name.DisplayName,
		Balances:       balances,
	}, nil
}

func (c *Client) mapTransaction(kind envelopeType, accountID string, t *transactionWire) (Transaction, error) {
	var d transactionEnc
	sealedV3, err := c.keys.decryptTo(kind, accountID, t.Enc, &d)
	if err != nil {
		return Transaction{}, err
	}
	if sealedV3 {
		if d.Amount == "" || d.Currency == "" || d.CreditDebitIndicator == "" {
			return Transaction{}, errIncompleteV3
		}
	} else {
		d.Currency, d.CreditDebitIndicator = t.Currency, t.CreditDebitIndicator
		d.Status, d.BankTransactionCode = t.Status, t.BankTransactionCode
	}
	amount := d.Amount
	if amount == "" {
		amount = "0"
	}
	return Transaction{
		ID:                      t.ID,
		Currency:                d.Currency,
		CreditDebitIndicator:    d.CreditDebitIndicator,
		Status:                  d.Status,
		BookingDate:             t.BookingDate,
		ValueDate:               t.ValueDate,
		TransactionDate:         t.TransactionDate,
		BankTransactionCode:     d.BankTransactionCode,
		Amount:                  amount,
		CreditorName:            d.CreditorName,
		CreditorIban:            d.CreditorIban,
		CreditorBban:            d.CreditorBban,
		CreditorAgentBic:        d.CreditorAgentBic,
		DebtorName:              d.DebtorName,
		DebtorIban:              d.DebtorIban,
		DebtorBban:              d.DebtorBban,
		DebtorAgentBic:          d.DebtorAgentBic,
		RemittanceInformation:   d.RemittanceInformation,
		Note:                    d.Note,
		ReferenceNumber:         d.ReferenceNumber,
		ExchangeRate:            d.ExchangeRate,
		MerchantCategoryCode:    d.MerchantCategoryCode,
		BalanceAfterTransaction: d.BalanceAfter,
		BalanceAfterCurrency:    d.BalanceAfterCurrency,
	}, nil
}

func (c *Client) getJSON(path string, out any) error {
	req, err := http.NewRequest(http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	return c.do(req, path, out)
}

func (c *Client) postJSON(path string, body, out any) error {
	return c.postJSONWithHeaders(path, body, nil, out)
}

func (c *Client) postJSONWithHeaders(path string, body any, headers map[string]string, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(req, path, out)
}

func (c *Client) do(req *http.Request, path string, out any) error {
	req.Header.Set("X-Api-Key", c.apiKey)
	req.Header.Set("User-Agent", "open-banking-io/go/"+Version)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s failed: %w", req.Method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if req.Method == http.MethodPost && strings.HasSuffix(path, "/sync") {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			return syncErrorFrom(req.Method, path, resp, body)
		}
		return fmt.Errorf("%s %s failed: %d %s", req.Method, path, resp.StatusCode, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s %s read failed: %w", req.Method, path, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s decode failed: %w", req.Method, path, err)
	}
	return nil
}

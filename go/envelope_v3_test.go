package openbanking

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type vectorV3 struct {
	Name            string
	Type            envelopeType
	Scope           string
	Seed            string
	EncryptionKeyV3 string
	PublicKey       string
	Plaintext       string
	Envelope        string
}

type vectorsV3 struct {
	Types             map[string]envelopeType
	Seed              string
	EncryptionKeyV3   string
	User              string
	Official          []vectorV3
	Valid             []vectorV3
	Invalid           []vectorV3
	InvalidContent    []vectorV3
	InvalidKeyStrings []struct{ Name, Key string }
}

func loadVectorsV3(t *testing.T) vectorsV3 {
	t.Helper()
	var v vectorsV3
	if err := json.Unmarshal(readFixtureFile(t, "envelope-v3-kat.json"), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Official)*len(v.Valid)*len(v.Invalid)*len(v.InvalidContent)*len(v.InvalidKeyStrings) == 0 {
		t.Fatal("the fixture has an empty list")
	}
	return v
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustKeyV3(t *testing.T, text string) *keyV3 {
	t.Helper()
	key, err := loadKeyV3(text)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestEnvelopeV3_UsesTheSharedTypeNumbers(t *testing.T) {
	for name, want := range map[string]envelopeType{
		"account": typeAccount, "displayName": typeDisplayName, "balance": typeBalance,
		"transaction": typeTransaction, "uid": typeUid, "sessionId": typeSessionID, "keyChallenge": typeKeyChallenge,
		"upcomingTransaction": typeUpcoming,
	} {
		if got := loadVectorsV3(t).Types[name]; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
}

// readV3 reads a vector the way the client reads a row of that type.
func readV3(t *testing.T, k keys, row vectorV3) (map[string]string, error) {
	t.Helper()
	var fields map[string]string
	_, err := k.decryptTo(row.Type, row.Scope, base64.StdEncoding.EncodeToString(unhex(t, row.Envelope)), &fields)
	return fields, err
}

// textFields are the fields of a vector's content that hold text.
func textFields(t *testing.T, row vectorV3) map[string]string {
	t.Helper()
	var content map[string]any
	if err := json.Unmarshal(unhex(t, row.Plaintext), &content); err != nil {
		t.Fatal(err)
	}
	fields := make(map[string]string)
	for name, value := range content {
		if text, ok := value.(string); ok {
			fields[name] = text
		}
	}
	return fields
}

func clientOfTheUserV3(t *testing.T, v vectorsV3) *Client {
	t.Helper()
	c, err := FromBundle(CredentialsBundle{APIBaseURL: "http://unused", APIKey: "k", User: v.User, EncryptionKeyV3: v.EncryptionKeyV3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func opensTo(t *testing.T, key *keyV3, row vectorV3) {
	t.Helper()
	got, err := key.open(row.Type, row.Scope, unhex(t, row.Envelope))
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(got) != row.Plaintext {
		t.Fatalf("got %x, want %s", got, row.Plaintext)
	}
}

func TestEnvelopeV3_OpensEveryValidVector(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientOfTheUserV3(t, v)
	for _, row := range v.Valid {
		t.Run(row.Name, func(t *testing.T) {
			opensTo(t, c.keys.v3, row)
			got, err := readV3(t, c.keys, row)
			if want := textFields(t, row); err != nil || !maps.Equal(got, want) {
				t.Errorf("content: %v, %v, want %v", got, err, want)
			}
		})
	}
}

func TestEnvelopeV3_FollowsTheOfficialVectors(t *testing.T) {
	for _, row := range loadVectorsV3(t).Official {
		t.Run(row.Name, func(t *testing.T) {
			key := mustKeyV3(t, row.EncryptionKeyV3)
			if got := hex.EncodeToString(key.publicKey); got != row.PublicKey {
				t.Errorf("public key %s, want %s", got, row.PublicKey)
			}
			opensTo(t, key, row)
		})
	}
}

func TestEnvelopeV3_RejectsEveryInvalidVector(t *testing.T) {
	v := loadVectorsV3(t)
	key := mustKeyV3(t, v.EncryptionKeyV3)
	for _, c := range v.Invalid {
		t.Run(c.Name, func(t *testing.T) {
			if got, err := key.open(c.Type, c.Scope, unhex(t, c.Envelope)); err == nil {
				t.Errorf("opened as %x", got)
			}
		})
	}
}

func TestEnvelopeV3_RejectsTheContentOfEveryInvalidContentVector(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientOfTheUserV3(t, v)
	for _, row := range v.InvalidContent {
		t.Run(row.Name, func(t *testing.T) {
			opensTo(t, c.keys.v3, row)
			if got, err := readV3(t, c.keys, row); err == nil {
				t.Errorf("accepted as %v", got)
			}
		})
	}
}

func TestLoadKeyV3_RejectsEveryInvalidKeyString(t *testing.T) {
	for _, c := range loadVectorsV3(t).InvalidKeyStrings {
		if _, err := loadKeyV3(c.Key); err == nil {
			t.Errorf("%s: accepted", c.Name)
		}
	}
}

// serveV3 answers like the API does for one account whose rows are all sealed as v3.
func serveV3(t *testing.T, v vectorsV3, change func(body string) string) *httptest.Server {
	t.Helper()
	env := func(name string) string {
		for _, c := range v.Valid {
			if c.Name == name {
				return base64.StdEncoding.EncodeToString(unhex(t, c.Envelope))
			}
		}
		t.Fatalf("no vector %q", name)
		return ""
	}
	id := v.Valid[0].Scope
	accounts := `[{"id":"` + id + `","currency":"EUR","enc":"` + env("all fields of an account") +
		`","displayNameEnc":"` + env("display name") + `","uidEnc":"` + env("uid") +
		`","balances":[{"type":"XXXX","currency":"XXX","enc":"` + env("all fields of a balance") + `"}]}]`
	page := `{"total":1,"items":[{"id":"t1","currency":"XXX","creditDebitIndicator":"CRDT","status":"PDNG","bookingDate":"2026-12-31","enc":"` +
		env("all fields of a transaction") + `"}],"upcoming":[{"id":"u1","currency":"SEK","creditDebitIndicator":"DBIT","enc":"` +
		env("upcoming transaction") + `"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := accounts
		if strings.HasSuffix(r.URL.Path, "/transactions") {
			body = page
		}
		_, _ = w.Write([]byte(change(body)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func clientV3(t *testing.T, v vectorsV3, url string) *Client {
	t.Helper()
	c, err := FromBundle(CredentialsBundle{APIBaseURL: url, APIKey: "k", EncryptionKeyV3: v.EncryptionKeyV3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func asServed(body string) string { return body }

func TestClient_ReadsV3Rows_WithOnlyAV3Key(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientV3(t, v, serveV3(t, v, asServed).URL)

	accounts, err := c.GetAccounts()
	if err != nil {
		t.Fatal(err)
	}
	a := accounts[0]
	if a.OwnerName != "Ann Example" || a.DisplayName != "Household" {
		t.Errorf("account = %+v", a)
	}
	if b := a.Balances[0]; b.Amount != "100.00" || b.Type != "ITBD" || b.Currency != "EUR" {
		t.Errorf("balance = %+v, want the sealed type and currency", b)
	}

	page, err := c.GetTransactions(a.ID, TransactionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	tx := page.Items[0]
	if tx.Amount != "12.50" || tx.CreditorName != "Bäckerei Ærø 🥐" || tx.BookingDate != "2026-12-31" {
		t.Errorf("transaction = %+v", tx)
	}
	if tx.CreditDebitIndicator != "DBIT" || tx.Currency != "EUR" || tx.Status != "BOOK" || tx.BankTransactionCode != `{"code":"PMNT","sub_code":"POSD","description":"Card payment"}` {
		t.Errorf("transaction = %+v, want the sealed DBIT, EUR, BOOK and code", tx)
	}
	if page.Upcoming[0].CreditorName != "Bäckerei Ærø 🥐" {
		t.Errorf("upcoming = %+v", page.Upcoming[0])
	}

	items, _, err := c.syncItems()
	if err != nil || items[0]["uid"] != "07cc67f4-45d6-494b-adac-09b5cbc7e2b5" {
		t.Errorf("uid = %v, %v", items, err)
	}
}

func TestClient_WithAV3Key_RefusesARowWithoutAnEnvelope(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientV3(t, v, "http://unused")
	id := v.Valid[0].Scope
	var account string
	for _, row := range v.Valid {
		if row.Name == "all fields of an account" {
			account = base64.StdEncoding.EncodeToString(unhex(t, row.Envelope))
		}
	}
	if got, err := c.mapAccount(&accountWire{ID: id, Enc: account}); err != nil || got.OwnerName != "Ann Example" {
		t.Errorf("complete account: %+v, %v", got, err)
	}
	if got, err := c.mapAccount(&accountWire{ID: id}); err == nil {
		t.Errorf("account: got %+v", got)
	}
	if got, err := c.mapAccount(&accountWire{ID: id, Enc: account, Balances: []balanceWire{{Type: "ITBD"}}}); err == nil {
		t.Errorf("balance: got %+v", got)
	}
	if got, err := c.mapTransaction(typeTransaction, id, &transactionWire{ID: "t1"}); err == nil {
		t.Errorf("transaction: got %+v", got)
	}
	var none map[string]string
	for _, kind := range []envelopeType{typeDisplayName, typeUid} {
		if _, err := c.keys.decryptTo(kind, id, "", &none); err != nil {
			t.Errorf("type %d may be missing: %v", kind, err)
		}
	}
}

func TestFromBundle_WithAV3Key_NeedsABaseURL(t *testing.T) {
	if _, err := FromBundle(CredentialsBundle{APIKey: "k", EncryptionKeyV3: loadVectorsV3(t).EncryptionKeyV3}, nil); err == nil {
		t.Error("accepted")
	}
}

func TestCredentialsBundle_WithoutAV3Key_IsSavedAsBefore(t *testing.T) {
	if saved, _ := json.Marshal(CredentialsBundle{}); strings.Contains(string(saved), "V3") {
		t.Errorf("saved as %s", saved)
	}
}

func TestClient_RefusesRowsOfAnotherUser(t *testing.T) {
	v := loadVectorsV3(t)
	url := serveV3(t, v, asServed).URL
	for user, want := range map[string]bool{"customer-1": true, "customer-2": false, "": true} {
		c, err := FromBundle(CredentialsBundle{APIBaseURL: url, APIKey: "k", User: user, EncryptionKeyV3: v.EncryptionKeyV3}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetAccounts(); (err == nil) != want {
			t.Errorf("user %q: %v", user, err)
		}
		if _, err := c.GetTransactions(v.Valid[0].Scope, TransactionQuery{}); (err == nil) != want {
			t.Errorf("transactions as user %q: %v", user, err)
		}
		if _, _, err := c.syncItems(); (err == nil) != want {
			t.Errorf("sync as user %q: %v", user, err)
		}
	}
}

func TestClient_WithBothKeys_OpensOldRowsToo(t *testing.T) {
	var kp struct{ PrivateKeyPkcs8B64 string }
	if err := json.Unmarshal(readFixtureFile(t, "keypair.json"), &kp); err != nil {
		t.Fatal(err)
	}
	var challenge struct{ Nonce, Envelope string }
	if err := json.Unmarshal(readFixtureFile(t, "recipient-key-challenge.json"), &challenge); err != nil {
		t.Fatal(err)
	}
	v := loadVectorsV3(t)
	both, err := loadKeys(kp.PrivateKeyPkcs8B64, v.EncryptionKeyV3)
	if err != nil {
		t.Fatal(err)
	}
	var old struct{ Nonce string }
	if _, err := both.decryptTo(typeUid, v.Valid[0].Scope, challenge.Envelope, &old); err != nil || old.Nonce != challenge.Nonce {
		t.Errorf("v1 row: %+v, %v", old, err)
	}

	if _, err := loadKeys(kp.PrivateKeyPkcs8B64, " "); err == nil {
		t.Error("a blank v3 key string counted as no key")
	}

	onlyV3, _ := loadKeys("", v.EncryptionKeyV3)
	onlyV1, _ := loadKeys(kp.PrivateKeyPkcs8B64, "")
	sealedV3 := base64.StdEncoding.EncodeToString(unhex(t, v.Valid[0].Envelope))
	if _, err := onlyV3.decryptTo(typeUid, v.Valid[0].Scope, challenge.Envelope, &old); err == nil {
		t.Error("a v1 row opened without a v1 key")
	}
	if _, err := onlyV1.decryptTo(typeTransaction, v.Valid[0].Scope, sealedV3, &old); err == nil || !strings.Contains(err.Error(), "v3") {
		t.Errorf("a v3 row without a v3 key: %v, want an error that names v3", err)
	}
}

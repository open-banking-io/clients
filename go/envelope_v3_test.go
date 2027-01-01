package openbanking

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha3"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type vectorV3 struct {
	Name      string
	Type      envelopeType
	Scope     string
	Seed      string
	PublicKey string
	Plaintext string
	Envelope  string
}

type vectorsV3 struct {
	Types           map[string]envelopeType
	Seed            string
	EncryptionKeyV3 string
	PublicKey       string
	Official        []vectorV3
	Valid           []vectorV3
	Invalid         []vectorV3
}

func loadVectorsV3(t *testing.T) vectorsV3 {
	t.Helper()
	var v vectorsV3
	if err := json.Unmarshal(readFixtureFile(t, "envelope-v3-kat.json"), &v); err != nil {
		t.Fatal(err)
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
		"transaction": typeTransaction, "uid": typeUid, "keyChallenge": typeKeyChallenge, "upcomingTransaction": typeUpcoming,
	} {
		if got := loadVectorsV3(t).Types[name]; got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
}

func TestEnvelopeV3_OpensEveryValidVector(t *testing.T) {
	v := loadVectorsV3(t)
	key := mustKeyV3(t, v.EncryptionKeyV3)
	for _, c := range v.Valid {
		t.Run(c.Name, func(t *testing.T) {
			got, err := key.open(c.Type, c.Scope, unhex(t, c.Envelope))
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(got) != c.Plaintext {
				t.Errorf("got %x, want %s", got, c.Plaintext)
			}
		})
	}
}

func TestEnvelopeV3_FollowsTheOfficialXWingVectors(t *testing.T) {
	for _, c := range loadVectorsV3(t).Official {
		t.Run(c.Name, func(t *testing.T) {
			key, err := newKeyV3(unhex(t, c.Seed))
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(key.publicKey); got != c.PublicKey {
				t.Errorf("public key %s, want %s", got, c.PublicKey)
			}
			if got, err := key.open(c.Type, c.Scope, unhex(t, c.Envelope)); err != nil || hex.EncodeToString(got) != c.Plaintext {
				t.Errorf("got %x, %v", got, err)
			}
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

func TestLoadKeyV3_RejectsADamagedKey(t *testing.T) {
	good := loadVectorsV3(t).EncryptionKeyV3
	for name, text := range map[string]string{
		"wrong prefix":       "obv1" + good[4:],
		"one letter changed": good[:20] + "x" + good[21:],
		"cut short":          good[:len(good)-4],
		"not base64url":      good[:20] + "+" + good[21:],
	} {
		if _, err := loadKeyV3(text); err == nil {
			t.Errorf("%s: accepted", name)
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
	if tx.CreditDebitIndicator != "DBIT" || tx.Currency != "EUR" || tx.Status != "BOOK" || tx.BankTransactionCode != "PMNT-CCRD-POSD" {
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
	account := sealV3(t, c.keys.v3, typeAccount, id, `{"user":"u"}`)
	if _, err := c.mapAccount(&accountWire{ID: id, Enc: account}); err != nil {
		t.Errorf("complete account: %v", err)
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
}

func TestClient_RefusesV3ContentThatIsNotAJSONObject(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientV3(t, v, "http://unused")
	id := v.Valid[0].Scope
	for _, content := range []string{"null", `"text"`, "{\"displayName\":\"a\xff\"}", `{"displayName":7}`} {
		var out displayNameEnc
		if _, err := c.keys.decryptTo(typeDisplayName, id, sealV3(t, c.keys.v3, typeDisplayName, id, content), &out); err == nil {
			t.Errorf("%q: accepted as %+v", content, out)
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

func TestClient_RefusesAnAccountOfAnotherUser(t *testing.T) {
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
		if _, _, err := c.syncItems(); (err == nil) != want {
			t.Errorf("sync as user %q: %v", user, err)
		}
	}
}

// sealV3 seals to key like the service does, for content the shared vectors do not have.
func sealV3(t *testing.T, key *keyV3, kind envelopeType, scope, content string) string {
	t.Helper()
	pqShared, pqCiphertext := key.mlkem.EncapsulationKey().Encapsulate()
	ephemeral, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	classicShared, err := ephemeral.ECDH(key.x25519.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	point := ephemeral.PublicKey().Bytes()
	shared := sha3.Sum256(slices.Concat(pqShared, classicShared, point, key.x25519.PublicKey().Bytes(), []byte(xwingLabel)))
	info := slices.Concat([]byte(envelopeInfoV3), key.header, []byte{byte(kind)}, unhex(t, strings.ReplaceAll(scope, "-", "")))
	gcm, nonce, err := hpkeOpenerV3(shared[:], info)
	if err != nil {
		t.Fatal(err)
	}
	padded := make([]byte, (4+len(content)+blockLenV3-1)/blockLenV3*blockLenV3)
	binary.BigEndian.PutUint32(padded, uint32(len(content)))
	copy(padded[4:], content)
	return base64.StdEncoding.EncodeToString(gcm.Seal(slices.Concat(key.header, pqCiphertext, point), nonce, padded, nil))
}

func TestClient_RefusesAV3RowWithoutItsRequiredFields(t *testing.T) {
	v := loadVectorsV3(t)
	c := clientV3(t, v, "http://unused")
	id := v.Valid[0].Scope
	full := map[envelopeType]map[string]any{
		typeTransaction: {"amount": "1", "currency": "EUR", "creditDebitIndicator": "DBIT", "fieldAddedLater": 1},
		typeBalance:     {"amount": "1", "currency": "EUR", "balanceType": "ITBD"},
	}
	read := func(kind envelopeType, content map[string]any) error {
		text, _ := json.Marshal(content)
		enc := sealV3(t, c.keys.v3, kind, id, string(text))
		if kind == typeTransaction {
			_, err := c.mapTransaction(kind, id, &transactionWire{Currency: "EUR", CreditDebitIndicator: "CRDT", Enc: enc})
			return err
		}
		_, err := c.mapAccount(&accountWire{
			ID: id, Enc: sealV3(t, c.keys.v3, typeAccount, id, "{}"),
			Balances: []balanceWire{{Type: "ITBD", Currency: "EUR", Enc: enc}},
		})
		return err
	}
	for kind, content := range full {
		if err := read(kind, content); err != nil {
			t.Errorf("type %d, complete: %v", kind, err)
		}
		for _, field := range []string{"amount", "currency", "creditDebitIndicator", "balanceType"} {
			if _, has := content[field]; !has {
				continue
			}
			less := maps.Clone(content)
			less[field] = nil
			if err := read(kind, less); err == nil {
				t.Errorf("type %d without %s: accepted", kind, field)
			}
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

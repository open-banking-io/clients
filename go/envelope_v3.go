package openbanking

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/mlkem"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Envelope v3: HPKE base mode with X-Wing (ML-KEM-768 and X25519), HKDF-SHA256 and AES-256-GCM.
// Wire: version(1)=0x03 | key id(8) | ML-KEM ciphertext(1088) | X25519 public key(32) | ciphertext | tag(16).
const (
	envVersion3    = 0x03
	headerLenV3    = 1 + 8
	encLenV3       = mlkem.CiphertextSize768 + 32
	blockLenV3     = 256
	seedLenV3      = 32
	checksumLenV3  = 4
	envelopeInfoV3 = "open-banking.io/envelope/v3"
	xwingLabel     = `\.//^\`
)

// envelopeType says what an envelope holds. It is part of what v3 authenticates.
type envelopeType byte

const (
	typeAccount      envelopeType = 1
	typeDisplayName  envelopeType = 2
	typeBalance      envelopeType = 3
	typeTransaction  envelopeType = 4
	typeUid          envelopeType = 5
	typeSessionID    envelopeType = 6
	typeKeyChallenge envelopeType = 7
	typeUpcoming     envelopeType = 8
)

// contentV3 lists the fields of a type: the ones that must hold text, then the ones that may be empty.
type contentV3 struct{ required, optional []string }

var transactionContentV3 = contentV3{
	required: []string{"amount", "currency", "creditDebitIndicator"},
	optional: []string{
		"status", "bankTransactionCode", "creditorName", "creditorIban", "creditorBban", "creditorAgentBic",
		"creditorEmail", "creditorPhone", "debtorName", "debtorIban", "debtorBban", "debtorAgentBic", "debtorEmail",
		"debtorPhone", "debtorCardIssuer", "debtorCardLast4", "remittanceInformation", "note", "referenceNumber",
		"referenceNumberSchema", "entryReference", "exchangeRate", "instructedAmount", "instructedCurrency",
		"merchantCategoryCode", "balanceAfter", "balanceAfterCurrency", "balanceAfterComputed", "rawJson", "user",
	},
}

var contentsV3 = map[envelopeType]contentV3{
	typeAccount:      {optional: []string{"ownerName", "iban", "bban", "accountName", "product", "usage", "description", "user"}},
	typeDisplayName:  {optional: []string{"displayName", "user"}},
	typeBalance:      {required: []string{"amount", "currency", "balanceType"}, optional: []string{"name", "user"}},
	typeTransaction:  transactionContentV3,
	typeUid:          {required: []string{"uid"}, optional: []string{"user"}},
	typeSessionID:    {required: []string{"sessionId"}, optional: []string{"user"}},
	typeKeyChallenge: {optional: []string{"nonce", "probe"}},
	typeUpcoming:     transactionContentV3,
}

var hpkeSuiteV3 = []byte{'H', 'P', 'K', 'E', 0x64, 0x7a, 0x00, 0x01, 0x00, 0x02}

var (
	keyStringV3    = regexp.MustCompile(`^obv3_sk_([A-Za-z0-9_-]{48})$`)
	sizeV3         = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	signedAmountV3 = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
)

type keyV3 struct {
	mlkem     *mlkem.DecapsulationKey768
	x25519    *ecdh.PrivateKey
	publicKey []byte
	header    []byte
}

// loadKeyV3 reads the encryptionKeyV3 string of a credentials bundle, exactly as it is written.
func loadKeyV3(text string) (*keyV3, error) {
	encoded := keyStringV3.FindStringSubmatch(text)
	if encoded == nil {
		return nil, errors.New("invalid v3 private key: it is obv3_sk_ and 48 more characters")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded[1])
	if err != nil {
		return nil, fmt.Errorf("invalid v3 private key: %w", err)
	}
	seed := raw[:seedLenV3]
	sum := sha256.Sum256(seed)
	if string(raw[seedLenV3:]) != string(sum[:checksumLenV3]) {
		return nil, errors.New("invalid v3 private key: the checksum does not match")
	}
	return newKeyV3(seed)
}

func newKeyV3(seed []byte) (*keyV3, error) {
	expanded := sha3.SumSHAKE256(seed, mlkem.SeedSize+32)
	pq, err := mlkem.NewDecapsulationKey768(expanded[:mlkem.SeedSize])
	if err != nil {
		return nil, fmt.Errorf("invalid v3 private key: %w", err)
	}
	classic, err := ecdh.X25519().NewPrivateKey(expanded[mlkem.SeedSize:])
	if err != nil {
		return nil, fmt.Errorf("invalid v3 private key: %w", err)
	}
	publicKey := append(pq.EncapsulationKey().Bytes(), classic.PublicKey().Bytes()...)
	id := sha256.Sum256(publicKey)
	return &keyV3{
		mlkem:     pq,
		x25519:    classic,
		publicKey: publicKey,
		header:    append([]byte{envVersion3}, id[:headerLenV3-1]...),
	}, nil
}

// open returns the content of a v3 envelope. scope is the account id the envelope belongs to.
func (k *keyV3) open(kind envelopeType, scope string, envelope []byte) ([]byte, error) {
	const fixed = headerLenV3 + encLenV3 + tagLen
	if len(envelope) < fixed+blockLenV3 || (len(envelope)-fixed)%blockLenV3 != 0 {
		return nil, errors.New("invalid v3 envelope: wrong length")
	}
	if string(envelope[:headerLenV3]) != string(k.header) {
		return nil, errors.New("the v3 envelope was sealed to another key")
	}
	if _, known := contentsV3[kind]; !known {
		return nil, fmt.Errorf("%d is not a type of v3 envelope", kind)
	}
	scopeID, err := hex.DecodeString(strings.ReplaceAll(scope, "-", ""))
	if err != nil || len(scopeID) != 16 {
		return nil, fmt.Errorf("%q is not a UUID", scope)
	}
	if (string(scopeID) == string(make([]byte, 16))) != (kind == typeKeyChallenge) {
		return nil, errors.New("every v3 envelope except a key challenge has a scope")
	}
	shared, err := k.decapsulate(envelope[headerLenV3 : headerLenV3+encLenV3])
	if err != nil {
		return nil, err
	}

	info := append([]byte(envelopeInfoV3), k.header...)
	info = append(info, byte(kind))
	info = append(info, scopeID...)
	gcm, nonce, err := hpkeOpenerV3(shared, info)
	if err != nil {
		return nil, err
	}
	padded, err := gcm.Open(nil, nonce, envelope[headerLenV3+encLenV3:], nil)
	if err != nil {
		return nil, fmt.Errorf("the v3 envelope does not open with this key, type and account: %w", err)
	}
	return unpadV3(padded)
}

func (k *keyV3) decapsulate(enc []byte) ([]byte, error) {
	pqShared, err := k.mlkem.Decapsulate(enc[:mlkem.CiphertextSize768])
	if err != nil {
		return nil, fmt.Errorf("invalid v3 envelope: %w", err)
	}
	ephemeral := enc[mlkem.CiphertextSize768:]
	point, err := ecdh.X25519().NewPublicKey(ephemeral)
	if err != nil {
		return nil, fmt.Errorf("invalid v3 envelope: %w", err)
	}
	classicShared, err := k.x25519.ECDH(point)
	if err != nil {
		return nil, fmt.Errorf("invalid v3 envelope: %w", err)
	}
	h := sha3.New256()
	for _, part := range [][]byte{pqShared, classicShared, ephemeral, k.x25519.PublicKey().Bytes(), []byte(xwingLabel)} {
		_, _ = h.Write(part)
	}
	return h.Sum(nil), nil
}

// hpkeOpenerV3 is the RFC 9180 key schedule in base mode, for one message.
func hpkeOpenerV3(shared, info []byte) (cipher.AEAD, []byte, error) {
	extract := func(salt []byte, label string, ikm []byte) ([]byte, error) {
		labeled := append([]byte("HPKE-v1"), hpkeSuiteV3...)
		labeled = append(labeled, label...)
		return hkdf.Extract(sha256.New, append(labeled, ikm...), salt)
	}
	pskIDHash, err := extract(nil, "psk_id_hash", nil)
	if err != nil {
		return nil, nil, err
	}
	infoHash, err := extract(nil, "info_hash", info)
	if err != nil {
		return nil, nil, err
	}
	secret, err := extract(shared, "secret", nil)
	if err != nil {
		return nil, nil, err
	}
	context := string([]byte{0}) + string(pskIDHash) + string(infoHash)
	expand := func(label string, length int) ([]byte, error) {
		labeled := string(binary.BigEndian.AppendUint16(nil, uint16(length))) + "HPKE-v1" + string(hpkeSuiteV3) + label + context // #nosec G115 -- 32 or 12
		return hkdf.Expand(sha256.New, secret, labeled, length)
	}
	key, err := expand("key", 32)
	if err != nil {
		return nil, nil, err
	}
	nonce, err := expand("base_nonce", nonceLen)
	if err != nil {
		return nil, nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	return gcm, nonce, err
}

// unpadV3 reads uint32_be(length) || content || zeros, with no more zeros than the block needs.
func unpadV3(padded []byte) ([]byte, error) {
	length := uint64(binary.BigEndian.Uint32(padded))
	content := padded[4:]
	room := uint64(len(content))
	if length == 0 || length > room || room-length >= blockLenV3 {
		return nil, errors.New("invalid v3 envelope: wrong content length")
	}
	padding := content[length:]
	if subtle.ConstantTimeCompare(padding, make([]byte, len(padding))) != 1 {
		return nil, errors.New("invalid v3 envelope: wrong padding")
	}
	return content[:length], nil
}

// keys holds at most one private key of each type. The first byte of an envelope picks the key.
type keys struct {
	v1   *ecdh.PrivateKey
	v3   *keyV3
	user string // whose rows the keys open; "" when unknown
}

func loadKeys(privateKeyPKCS8B64, encryptionKeyV3 string) (keys, error) {
	var k keys
	var err error
	if strings.TrimSpace(privateKeyPKCS8B64) != "" {
		if k.v1, err = loadPrivateKey(privateKeyPKCS8B64); err != nil {
			return keys{}, err
		}
	}
	if encryptionKeyV3 != "" {
		if k.v3, err = loadKeyV3(encryptionKeyV3); err != nil {
			return keys{}, err
		}
	}
	return k, nil
}

// decryptTo opens a base64 envelope of either version and unmarshals its JSON into out. It reports
// whether the values came from a v3 envelope, which seals more fields than v1.
func (k keys) decryptTo(kind envelopeType, scope, envelopeB64 string, out any) (sealedV3 bool, err error) {
	if envelopeB64 == "" {
		if k.v3 != nil && kind != typeDisplayName && kind != typeUid {
			return false, errors.New("the service returned a row without an envelope")
		}
		return false, nil
	}
	raw, err := base64.StdEncoding.DecodeString(envelopeB64)
	if err != nil {
		return false, fmt.Errorf("invalid base64 envelope: %w", err)
	}
	var plaintext []byte
	sealedV3 = len(raw) > 0 && raw[0] == envVersion3
	switch {
	case sealedV3 && k.v3 == nil:
		return false, errors.New("this row needs a v3 key; export your credentials file again")
	case sealedV3:
		plaintext, err = k.v3.open(kind, scope, raw)
	case k.v1 == nil:
		return false, errors.New("this row needs the older encryption key, which the credentials do not have")
	default:
		plaintext, err = decryptEnvelope(k.v1, raw)
	}
	if err != nil {
		return false, err
	}
	if sealedV3 {
		if plaintext, err = listedFieldsV3(kind, plaintext, k.user); err != nil {
			return false, err
		}
	}
	if err := json.Unmarshal(plaintext, out); err != nil {
		return false, fmt.Errorf("invalid envelope payload: %w", err)
	}
	return sealedV3, nil
}

// listedFieldsV3 refuses content the format forbids, and rows of another user when user is known. It
// returns the fields listed for the type, as JSON.
func listedFieldsV3(kind envelopeType, plaintext []byte, user string) ([]byte, error) {
	var content map[string]json.RawMessage
	if !utf8.Valid(plaintext) || json.Unmarshal(plaintext, &content) != nil || content == nil {
		return nil, errors.New("invalid v3 envelope: the content is not a UTF-8 JSON object")
	}
	listed := contentsV3[kind]
	fields := make(map[string]string)
	for i, name := range slices.Concat(listed.required, listed.optional) {
		var text *string
		if raw, has := content[name]; has && json.Unmarshal(raw, &text) != nil {
			return nil, fmt.Errorf("invalid v3 envelope: %s is not text", name)
		}
		if i < len(listed.required) && (text == nil || *text == "") {
			return nil, fmt.Errorf("invalid v3 envelope: %s is missing", name)
		}
		if text != nil {
			fields[name] = *text
		}
	}
	var amount *regexp.Regexp
	switch kind {
	case typeBalance:
		amount = signedAmountV3
	case typeTransaction, typeUpcoming:
		amount = sizeV3
		if direction := fields["creditDebitIndicator"]; direction != "CRDT" && direction != "DBIT" {
			return nil, errors.New("invalid v3 envelope: the direction is neither CRDT nor DBIT")
		}
	}
	after, hasAfter := fields["balanceAfter"]
	if amount != nil && (!amount.MatchString(fields["amount"]) || hasAfter && !signedAmountV3.MatchString(after)) {
		return nil, errors.New("invalid v3 envelope: an amount is not a decimal number")
	}
	if kind != typeKeyChallenge && user != "" && fields["user"] != user {
		return nil, errors.New("the v3 envelope belongs to another user")
	}
	return json.Marshal(fields)
}

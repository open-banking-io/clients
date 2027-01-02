//go:build go1.26

package openbanking

import (
	"crypto/hpke"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
)

func TestEnvelopeV3_OpensWithGosOwnHPKE(t *testing.T) {
	v := loadVectorsV3(t)
	for i := range v.Valid {
		v.Valid[i].Seed = v.Seed
	}
	for _, row := range slices.Concat(v.Official, v.Valid) {
		t.Run(row.Name, func(t *testing.T) {
			key, err := hpke.MLKEM768X25519().NewPrivateKey(unhex(t, row.Seed))
			if err != nil {
				t.Fatal(err)
			}
			envelope := unhex(t, row.Envelope)
			info := slices.Concat([]byte(envelopeInfoV3), envelope[:headerLenV3], []byte{byte(row.Type)},
				unhex(t, strings.ReplaceAll(row.Scope, "-", "")))
			padded, err := hpke.Open(key, hpke.HKDFSHA256(), hpke.AES256GCM(), info, envelope[headerLenV3:])
			if err != nil {
				t.Fatal(err)
			}
			if got, err := unpadV3(padded); err != nil || hex.EncodeToString(got) != row.Plaintext {
				t.Errorf("got %x, %v, want %s", got, err, row.Plaintext)
			}
		})
	}
}

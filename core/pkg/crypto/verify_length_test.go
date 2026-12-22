package crypto

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Keys and signatures reach Verify straight off the wire, so any length must
// give an answer, and only the scheme's own lengths may give a positive one.
func TestVerifyRejectsWrongLengths(t *testing.T) {
	const seed = "0x9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
	content := []byte("content")

	for _, name := range []SchemeName{Sr25519, Ed25519, Secp256k1} {
		t.Run(string(name), func(t *testing.T) {
			scheme, err := CreateScheme(name, seed)
			require.NoError(t, err)
			signature, err := scheme.Sign(content)
			require.NoError(t, err)
			key := scheme.PublicKey()

			ok, err := Verify(name, key, content, signature)
			require.NoError(t, err)
			require.True(t, ok)

			check := func(what string, key, signature []byte) {
				t.Helper()
				assert.NotPanics(t, func() {
					ok, err := Verify(name, key, content, signature)
					assert.NoError(t, err)
					assert.False(t, ok, what)
				}, what)
			}
			check("nil key", nil, signature)
			check("short key", key[:len(key)-1], signature)
			check("long key", append(append([]byte{}, key...), 0), signature)
			check("nil signature", key, nil)
			check("one-byte signature", key, signature[:1])
			check("short signature", key, signature[:len(signature)-1])
			check("long signature", key, append(append([]byte{}, signature...), 0))
		})
	}
}

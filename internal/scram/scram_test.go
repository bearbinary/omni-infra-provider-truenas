package scram_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/fips140"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"math/big"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/scram"
)

const (
	username        = "omni"
	secret          = "abcdefghijklmnopqrstuvwxyz-BCDEFGHIJKLMNOPQRSTUVWXYZ0123456789ab"
	apiKey          = "7-" + secret
	clientNonce     = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	serverNonce     = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8iV5PqOatXt2X0jCJXTSRjcE+QjuTUZpAdGM05gBh0EA=="
	salt            = "0123456789abcdef"
	iterations      = 50_000
	serverFirst     = "r=" + serverNonce + ",s=MDEyMzQ1Njc4OWFiY2RlZg==,i=50000"
	clientFirstBare = "n=omni:7,r=" + clientNonce
)

func clientNonceBytes() []byte {
	nonce := make([]byte, 32)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	return nonce
}

func hmacSHA512(key []byte, message string) []byte {
	mac := hmac.New(sha512.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

var saltedPassword = sync.OnceValues(func() ([]byte, error) {
	return pbkdf2.Key(sha512.New, secret, []byte(salt), iterations, sha512.Size)
})

func serverSideKey(t *testing.T, label string) []byte {
	t.Helper()
	password, err := saltedPassword()
	require.NoError(t, err)
	return hmacSHA512(password, label)
}

func requireServerAcceptsProof(t *testing.T, clientFinal string) {
	t.Helper()

	withoutProof, encodedProof, found := strings.Cut(clientFinal, ",p=")
	require.True(t, found, "client-final has no proof: %q", clientFinal)
	proof, err := base64.StdEncoding.DecodeString(encodedProof)
	require.NoError(t, err)
	require.Len(t, proof, sha512.Size)

	storedKey := sha512.Sum512(serverSideKey(t, "Client Key"))
	clientSignature := hmacSHA512(storedKey[:], clientFirstBare+","+serverFirst+","+withoutProof)
	recoveredClientKey := make([]byte, sha512.Size)
	subtle.XORBytes(recoveredClientKey, proof, clientSignature)
	require.Equal(t, storedKey, sha512.Sum512(recoveredClientKey))
}

func TestClientFirst(t *testing.T) {
	t.Parallel()

	unbound := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
	message, err := unbound.ClientFirst()
	require.NoError(t, err)
	assert.Equal(t, "n,,"+clientFirstBare, message)

	bound := unbound
	bound.ChannelBinding = []byte("certificate hash")
	message, err = bound.ClientFirst()
	require.NoError(t, err)
	assert.Equal(t, "p=tls-server-end-point,,"+clientFirstBare, message)
}

func TestClientFirstRejectsAPIKeyWithoutSeparator(t *testing.T) {
	t.Parallel()

	const malformedKey = "keywithoutseparator"
	exchange := scram.Exchange{Username: username, APIKey: malformedKey, Nonce: clientNonceBytes()}
	message, err := exchange.ClientFirst()
	assert.Empty(t, message)
	require.ErrorContains(t, err, "API key")
	assert.NotContains(t, err.Error(), malformedKey)
}

func TestClientFinalProofIsAcceptedByServer(t *testing.T) {
	t.Parallel()

	exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
	message, _, err := exchange.ClientFinal(serverFirst)
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(message, "c=biws,r="+serverNonce+",p="), message)
	requireServerAcceptsProof(t, message)
}

func TestClientFinalCarriesChannelBinding(t *testing.T) {
	t.Parallel()

	exchange := scram.Exchange{
		Username:       username,
		APIKey:         apiKey,
		Nonce:          clientNonceBytes(),
		ChannelBinding: []byte("certificate hash"),
	}
	message, _, err := exchange.ClientFinal(serverFirst)
	require.NoError(t, err)

	bindingField, _, _ := strings.Cut(message, ",")
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(bindingField, "c="))
	require.NoError(t, err)
	assert.Equal(t, "p=tls-server-end-point,,certificate hash", string(decoded))
	requireServerAcceptsProof(t, message)
}

func TestClientFinalRejectsServerNonceNotExtendingClientNonce(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"different client part": base64.StdEncoding.EncodeToString(make([]byte, 64)),
		"nothing added":         clientNonce,
		"not base64":            serverNonce + "*",
	}
	for name, received := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
			_, _, err := exchange.ClientFinal("r=" + received + ",s=MDEyMzQ1Njc4OWFiY2RlZg==,i=50000")
			assert.ErrorContains(t, err, "invalid nonce")
		})
	}
}

func TestVerifyServerFinal(t *testing.T) {
	t.Parallel()

	exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
	message, expected, err := exchange.ClientFinal(serverFirst)
	require.NoError(t, err)

	withoutProof, _, _ := strings.Cut(message, ",p=")
	serverKey := serverSideKey(t, "Server Key")
	signature := hmacSHA512(serverKey, clientFirstBare+","+serverFirst+","+withoutProof)
	assert.NoError(t, scram.VerifyServerFinal(expected, "v="+base64.StdEncoding.EncodeToString(signature)))

	signature[0] ^= 1
	assert.ErrorContains(t,
		scram.VerifyServerFinal(expected, "v="+base64.StdEncoding.EncodeToString(signature)),
		"server signature mismatch")
}

func selfSignedCertificate(t *testing.T, key crypto.Signer) *x509.Certificate {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return certificate
}

func TestChannelBindingHashesCertificate(t *testing.T) {
	t.Parallel()

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	raw := []byte("certificate der")
	sha256Sum := func(der []byte) []byte { sum := sha256.Sum256(der); return sum[:] }
	sha384Sum := func(der []byte) []byte { sum := sha512.Sum384(der); return sum[:] }
	sha512Sum := func(der []byte) []byte { sum := sha512.Sum512(der); return sum[:] }

	tests := []struct {
		name        string
		certificate *x509.Certificate
		hash        func([]byte) []byte
	}{
		{"ECDSA-SHA256", selfSignedCertificate(t, ecdsaKey), sha256Sum},
		{"RSA-SHA256", selfSignedCertificate(t, rsaKey), sha256Sum},
		{"RSA-PSS-SHA256", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA256WithRSAPSS}, sha256Sum},
		{"RSA-MD5 promoted", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.MD5WithRSA}, sha256Sum},
		{"RSA-SHA1 promoted", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA1WithRSA}, sha256Sum},
		{"ECDSA-SHA1 promoted", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.ECDSAWithSHA1}, sha256Sum},
		{"RSA-SHA384", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA384WithRSA}, sha384Sum},
		{"RSA-PSS-SHA384", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA384WithRSAPSS}, sha384Sum},
		{"ECDSA-SHA384", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.ECDSAWithSHA384}, sha384Sum},
		{"RSA-SHA512", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA512WithRSA}, sha512Sum},
		{"RSA-PSS-SHA512", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.SHA512WithRSAPSS}, sha512Sum},
		{"ECDSA-SHA512", &x509.Certificate{Raw: raw, SignatureAlgorithm: x509.ECDSAWithSHA512}, sha512Sum},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			binding, err := scram.ChannelBinding(tt.certificate)
			require.NoError(t, err)
			assert.Equal(t, tt.hash(tt.certificate.Raw), binding)
		})
	}
}

func TestChannelBindingRejectsEd25519(t *testing.T) {
	t.Parallel()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	_, err = scram.ChannelBinding(selfSignedCertificate(t, key))
	assert.ErrorContains(t, err, "Ed25519")
}

func TestClientFinalRejectsUndecodableSalt(t *testing.T) {
	t.Parallel()

	exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
	_, _, err := exchange.ClientFinal("r=" + serverNonce + ",s=not*base64,i=50000")
	assert.ErrorContains(t, err, "invalid salt")
}

func TestClientFinalRejectsUnparseableIterationCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		iterations string
	}{
		{"missing field", ""},
		{"non-numeric", ",i=many"},
		{"trailing extension", ",i=50000,x=extension"},
		{"overflows int", ",i=9223372036854775808"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
			_, _, err := exchange.ClientFinal("r=" + serverNonce + ",s=MDEyMzQ1Njc4OWFiY2RlZg==" + tt.iterations)
			assert.ErrorContains(t, err, "invalid iteration count")
		})
	}
}

func TestClientFinalRejectsIterationCountOutsideRange(t *testing.T) {
	t.Parallel()

	for _, received := range []string{"49999", "1000001", "9223372036854775807"} {
		t.Run(received, func(t *testing.T) {
			t.Parallel()

			exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
			_, _, err := exchange.ClientFinal("r=" + serverNonce + ",s=MDEyMzQ1Njc4OWFiY2RlZg==,i=" + received)
			assert.ErrorContains(t, err, "iteration count "+received+" outside allowed range 50000 to 1000000")
		})
	}
}

// FIPS 140-only mode refuses the short salt before iterating, so reaching the
// derivation error also shows that both range boundaries are accepted.
func TestClientFinalReturnsKeyDerivationFailureAtRangeBoundaries(t *testing.T) {
	t.Parallel()

	if !fips140.Enforced() {
		inFIPSOnlyMode := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
		inFIPSOnlyMode.Env = append(os.Environ(), "GODEBUG=fips140=only")
		output, err := inFIPSOnlyMode.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}

	for _, boundary := range []string{"50000", "1000000"} {
		exchange := scram.Exchange{Username: username, APIKey: apiKey, Nonce: clientNonceBytes()}
		message, _, err := exchange.ClientFinal("r=" + serverNonce + ",s=c2hvcnQ=,i=" + boundary)
		assert.ErrorContains(t, err, "derive salted password")
		assert.Empty(t, message)
	}
}

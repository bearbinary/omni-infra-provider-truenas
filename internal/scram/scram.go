// Package scram implements the client side of TrueNAS API-key SCRAM-SHA-512 authentication.
package scram

import (
	"bytes"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	minIterations = 50_000
	maxIterations = 1_000_000
)

type Exchange struct {
	Username       string
	APIKey         string
	Nonce          []byte
	ChannelBinding []byte
}

func (e Exchange) ClientFirst() (string, error) {
	if !strings.Contains(e.APIKey, "-") {
		return "", errors.New(`scram: API key is not in "<id>-<secret>" form`)
	}
	return e.gs2Header() + e.clientFirstBare(), nil
}

func (e Exchange) gs2Header() string {
	if e.ChannelBinding == nil {
		return "n,,"
	}
	return "p=tls-server-end-point,,"
}

func (e Exchange) clientFirstBare() string {
	keyID, _, _ := strings.Cut(e.APIKey, "-")
	return "n=" + e.Username + ":" + keyID + ",r=" + base64.StdEncoding.EncodeToString(e.Nonce)
}

func (e Exchange) ClientFinal(serverFirst string) (message, expectedServerFinal string, err error) {
	serverNonce, attributes, _ := strings.Cut(strings.TrimPrefix(serverFirst, "r="), ",s=")
	decodedNonce, err := base64.StdEncoding.DecodeString(serverNonce)
	if err != nil || !bytes.HasPrefix(decodedNonce, e.Nonce) || len(decodedNonce) == len(e.Nonce) {
		return "", "", errors.New("scram: invalid nonce: server nonce does not extend client nonce")
	}
	encodedSalt, encodedIterations, _ := strings.Cut(attributes, ",i=")
	salt, err := base64.StdEncoding.DecodeString(encodedSalt)
	if err != nil {
		return "", "", fmt.Errorf("scram: invalid salt in server-first message: %w", err)
	}
	iterations, err := strconv.Atoi(encodedIterations)
	if err != nil {
		return "", "", fmt.Errorf("scram: invalid iteration count in server-first message: %w", err)
	}
	if iterations < minIterations || iterations > maxIterations {
		return "", "", fmt.Errorf("scram: iteration count %d outside allowed range %d to %d", iterations, minIterations, maxIterations)
	}
	_, secret, _ := strings.Cut(e.APIKey, "-")

	saltedPassword, err := pbkdf2.Key(sha512.New, secret, salt, iterations, sha512.Size)
	if err != nil {
		return "", "", fmt.Errorf("scram: derive salted password: %w", err)
	}
	clientKey := hmacSHA512(saltedPassword, "Client Key")
	storedKey := sha512.Sum512(clientKey)

	channelBindingInput := append([]byte(e.gs2Header()), e.ChannelBinding...)
	withoutProof := "c=" + base64.StdEncoding.EncodeToString(channelBindingInput) + ",r=" + serverNonce
	authMessage := e.clientFirstBare() + "," + serverFirst + "," + withoutProof

	proof := make([]byte, sha512.Size)
	subtle.XORBytes(proof, clientKey, hmacSHA512(storedKey[:], authMessage))

	message = withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof)

	serverKey := hmacSHA512(saltedPassword, "Server Key")
	expectedServerFinal = "v=" + base64.StdEncoding.EncodeToString(hmacSHA512(serverKey, authMessage))

	return message, expectedServerFinal, nil
}

func VerifyServerFinal(expected, received string) error {
	if subtle.ConstantTimeCompare([]byte(expected), []byte(received)) != 1 {
		return errors.New("scram: server signature mismatch")
	}
	return nil
}

func ChannelBinding(certificate *x509.Certificate) ([]byte, error) {
	switch certificate.SignatureAlgorithm {
	case x509.MD5WithRSA, x509.SHA1WithRSA, x509.ECDSAWithSHA1,
		x509.SHA256WithRSA, x509.SHA256WithRSAPSS, x509.ECDSAWithSHA256:
		sum := sha256.Sum256(certificate.Raw)
		return sum[:], nil
	case x509.SHA384WithRSA, x509.SHA384WithRSAPSS, x509.ECDSAWithSHA384:
		sum := sha512.Sum384(certificate.Raw)
		return sum[:], nil
	case x509.SHA512WithRSA, x509.SHA512WithRSAPSS, x509.ECDSAWithSHA512:
		sum := sha512.Sum512(certificate.Raw)
		return sum[:], nil
	default:
		return nil, fmt.Errorf("scram: no channel binding hash for certificate signature algorithm %s", certificate.SignatureAlgorithm)
	}
}

func hmacSHA512(key []byte, message string) []byte {
	mac := hmac.New(sha512.New, key)
	mac.Write([]byte(message))
	return mac.Sum(nil)
}

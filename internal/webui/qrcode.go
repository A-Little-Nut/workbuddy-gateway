package webui

import (
	"encoding/base64"
	"log"

	"github.com/skip2/go-qrcode"
)

// qrPNGSize is the encoded bitmap size. The step renders it at 176 CSS pixels,
// so a phone camera gets a sharp module grid on a 2x screen.
const qrPNGSize = 384

// authQRDataURI renders the authorisation URL as a PNG QR code and returns it
// as a data URI ready for an <img src>. The payload is the authUrl byte for
// byte: the upstream matches the scanned link against the state it issued, so
// nothing here may rewrite, shorten or re-encode it.
//
// An empty string means the code could not be produced (only possible for
// absurdly long input); the caller then shows the link alone rather than a
// broken image.
func authQRDataURI(authURL string) string {
	if authURL == "" {
		return ""
	}
	png, err := qrcode.Encode(authURL, qrcode.Medium, qrPNGSize)
	if err != nil {
		log.Printf("WARN: [ui] qr encode failed for auth url: %v", err)
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

// AuthQRImage is the QR data URI of the pending authorisation URL, or "" when
// the page carries none.
func (d page) AuthQRImage() string { return authQRDataURI(d.AuthURL) }

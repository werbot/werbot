package sitequery

import (
	"crypto/sha256"
	"encoding/hex"
)

// noBody is the hash of an empty body, which has no line in an approval text.
var noBody = hex.EncodeToString(sha256.New().Sum(nil))

// StepText is the operation text of a request that is not sent yet, of which
// only the hash of the body is known (bodySHA256, lower-case hex, "" without a
// body), and what its approval covers: the gateway builds the same two from
// the request itself (Text, ApprovalText). path is canonical and decoded. A
// body field a rule needs is not known, so its text is opaque.
func (c *Classifier) StepText(method, path, rawQuery, bodySHA256 string) (text, approval string) {
	text = Text(Request{Method: method, Path: path, RawQuery: rawQuery, BodyField: c.BodyField(method, path)})
	if bodySHA256 == noBody {
		bodySHA256 = ""
	}
	return text, withBodySHA256(text, bodySHA256)
}

// withBodySHA256 is the operation text with the line of its body's hash, ""
// being no body.
func withBodySHA256(text, sum string) string {
	if sum == "" {
		return text
	}
	return text + "\nbody sha256: " + sum
}

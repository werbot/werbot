package recstore

import (
	"bytes"
	"io"
	"net/http"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
)

// maxAnswer and maxPage are the most bytes of an answer of an own bucket. A page
// is a listing of up to 1000 objects, whose keys and versions take up to 3 KiB
// each. The XML decoder can need more than 50 times the bytes of an answer that is
// made for it, so nothing else gets the limit of a page.
//
// The answer to a deletion names each object of the request again, with a code
// and a message when it is refused: perObject times the request is enough also
// for the shortest keys, and a deletion of one object stays near maxAnswer.
const (
	maxAnswer = 64 << 10
	maxPage   = 4 << 20
	perObject = 8
)

// ownClient is the HTTP client of an own bucket. Another party writes the
// answers, and the SDK reads an error or a document into memory without a limit.
type ownClient struct{ *http.Client }

// Do reads the whole answer, so that one longer than its limit is an error of
// the request: the SDK takes a 200 for success without the end of its body, and
// a status such as 501 says something too. Only an object that is there is left
// to its reader, which has its own limit. The SDK names the operation that was
// asked for; the address would not do, for it carries keys and versions.
func (c ownClient) Do(r *http.Request) (*http.Response, error) {
	res, err := c.Client.Do(r)
	if err != nil {
		return res, err
	}
	limit := int64(maxAnswer)
	if res.StatusCode/100 == 2 {
		switch awsmiddleware.GetOperationName(r.Context()) {
		case "GetObject":
			return res, nil
		case "ListObjectVersions", "ListObjectsV2":
			limit = maxPage
		case "DeleteObjects":
			limit = min(maxAnswer+perObject*max(r.ContentLength, 0), maxPage)
		}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(nil, res.Body, limit))
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

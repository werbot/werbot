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
// a status such as 501 says something too. A success without the mark of its
// operation is an error as well. Only an object that is there is left to its
// reader, which has its own limit. The SDK names the operation that was asked for;
// the address would not do, for it carries keys and versions.
func (c ownClient) Do(r *http.Request) (*http.Response, error) {
	res, err := c.Client.Do(r)
	if err != nil {
		return res, err
	}
	operation, success := awsmiddleware.GetOperationName(r.Context()), res.StatusCode/100 == 2
	if success && operation == "GetObject" && res.Header.Get("ETag") != "" {
		return res, nil
	}
	defer res.Body.Close()
	limit := int64(maxAnswer)
	if success {
		limit = successLimit(operation, r.ContentLength)
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, res.Body, limit))
	if err != nil {
		return nil, err
	}
	if success && !marks[operation].on(res.Header, body) {
		return nil, errNotS3
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// successLimit is the most bytes of the success of operation, for which sent
// bytes were sent.
func successLimit(operation string, sent int64) int64 {
	switch operation {
	case "ListObjectVersions", "ListObjectsV2":
		return maxPage
	case "DeleteObjects":
		return min(maxAnswer+perObject*max(sent, 0), maxPage)
	}
	return maxAnswer
}

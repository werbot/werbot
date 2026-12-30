package recstore

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strconv"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
)

// maxAnswer and maxPage are the most bytes of an answer of an own bucket. A page
// is a listing of up to 1000 objects, whose keys and versions take up to 3 KiB
// each; one that was asked for fewer has perKey for each of them. The XML decoder
// can need more than 50 times the bytes of an answer that is made for it, so
// nothing else gets the limit of a page.
//
// The answer to a deletion names each object of the request again, with a code
// and a message when it is refused: perObject times the request is enough also
// for the shortest keys, and a deletion of one object stays near maxAnswer.
const (
	maxAnswer = 64 << 10
	maxPage   = 4 << 20
	perObject = 8
	perKey    = 4 << 10
)

// ownClient is the HTTP client of an own bucket. Another party writes the
// answers, and the SDK reads an error or a document into memory without a limit.
type ownClient struct {
	*http.Client
	complete *http.Client // for CompleteMultipartUpload
}

// newOwnClient is the ownClient over hc. A store joins the parts of an upload
// before it answers, or before it sends the first header: for 10,000 parts that
// takes longer than hc may wait for one. The end of an upload alone waits as long
// as a part may take, on connections of its own that are made as those of hc.
func newOwnClient(hc *http.Client) ownClient {
	complete := *hc
	if t, ok := hc.Transport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = partTimeout
		complete.Transport = t
	}
	return ownClient{hc, &complete}
}

// Do reads the whole answer, so that one longer than its limit is an error of
// the request: the SDK takes a 200 for success without the end of its body, and
// a status such as 501 says something too. A success without the mark of its
// operation is an error as well. Only an object that is there is left to its
// reader, which has its own limit. The SDK names the operation that was asked for;
// the address would not do, for it carries keys and versions.
func (c ownClient) Do(r *http.Request) (*http.Response, error) {
	operation, client := awsmiddleware.GetOperationName(r.Context()), c.Client
	if operation == "CompleteMultipartUpload" {
		client = c.complete
	}
	res, err := client.Do(r)
	if err != nil {
		return res, err
	}
	success := res.StatusCode/100 == 2
	if success && operation == "GetObject" && res.Header.Get("ETag") != "" {
		return res, nil
	}
	limit := int64(maxAnswer)
	if success {
		limit = successLimit(operation, r.URL.Query(), r.ContentLength)
	}
	return wholeAnswer(res, operation, limit)
}

// wholeAnswer is res, the answer to operation, with its body read. A body longer than
// limit is an error, and so is a success without the mark of the operation.
func wholeAnswer(res *http.Response, operation string, limit int64) (*http.Response, error) {
	defer res.Body.Close()
	body, err := io.ReadAll(http.MaxBytesReader(nil, res.Body, limit))
	if err != nil {
		return nil, err
	}
	if res.StatusCode/100 == 2 && !marks[operation].on(res.Header, body) {
		return nil, errNotS3
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// successLimit is the most bytes of the success of operation, which was asked
// with query and for which sent bytes were sent.
func successLimit(operation string, query url.Values, sent int64) int64 {
	switch operation {
	case "ListObjectVersions", "ListObjectsV2":
		if keys, err := strconv.ParseUint(query.Get("max-keys"), 10, 16); err == nil {
			return min(maxAnswer+perKey*int64(keys), maxPage)
		}
		return maxPage
	case "DeleteObjects":
		return min(maxAnswer+perObject*max(sent, 0), maxPage)
	}
	return maxAnswer
}

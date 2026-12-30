package kubeproxy

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// How the status of a command names its exit code.
const (
	reasonExitCode = "NonZeroExitCode"
	causeExitCode  = "ExitCode"
)

// maxStatus bounds the status of a command and the answer to a refused exec.
const maxStatus = 64 << 10

// ErrTruncated is a command whose stream broke before its status came: how it
// ended is not known.
var ErrTruncated = errors.New("the stream of the cluster broke")

// ExitError is the end of a command with a code other than 0.
type ExitError struct{ Code int }

func (e *ExitError) Error() string {
	return fmt.Sprintf("command terminated with exit code %d", e.Code)
}

// StatusError is a refusal or a failure in words meant for the client: of the
// gateway or of the cluster.
type StatusError struct {
	Code            int
	Reason, Message string
}

func (e *StatusError) Error() string { return e.Message }

// commandStatus is the Status at the end of a command.
type commandStatus struct {
	status
	Details statusDetails `json:"details,omitzero"`
}

type statusDetails struct {
	Causes []statusCause `json:"causes"`
}

type statusCause struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// statusOf is the status that tells a client of err. An error of another type may
// name addresses of the cluster's network: only its cause is told.
func statusOf(err error) []byte {
	s := commandStatus{status: status{Kind: "Status", APIVersion: "v1", Status: "Failure"}}
	exit, isExit := errors.AsType[*ExitError](err)
	own, isOwn := errors.AsType[*StatusError](err)
	switch {
	case err == nil:
		s.Status = "Success"
	case isExit:
		s.Reason, s.Message = reasonExitCode, err.Error()
		s.Details.Causes = []statusCause{{Reason: causeExitCode, Message: strconv.Itoa(exit.Code)}}
	case isOwn:
		s.Code, s.Reason, s.Message = own.Code, own.Reason, own.Message
	case errors.Is(err, ErrTruncated):
		s.Code, s.Reason, s.Message = http.StatusServiceUnavailable, reasonUnavailable, "werbot: "+ErrTruncated.Error()
	default:
		s.Code, s.Reason, s.Message = http.StatusServiceUnavailable, reasonUnavailable, errUnavailable+cause(err)
	}
	b, _ := json.Marshal(s) // strings and numbers
	return b
}

// readStatus is the end of a command as r, its error stream, tells it: nil for
// code 0.
func readStatus(r io.Reader) error {
	var s commandStatus
	if b, err := io.ReadAll(io.LimitReader(r, maxStatus)); err != nil || json.Unmarshal(b, &s) != nil {
		return ErrTruncated
	}
	switch {
	case s.Status == "Success":
		return nil
	case s.Status != "Failure":
		return ErrTruncated
	case s.Reason == reasonExitCode:
		for _, c := range s.Details.Causes {
			if code, err := strconv.ParseInt(c.Message, 10, 32); c.Reason == causeExitCode && err == nil && code != 0 { // 32: the session keeps no more
				return &ExitError{Code: int(code)}
			}
		}
	}
	return &StatusError{Code: cmp.Or(s.Code, http.StatusInternalServerError), Reason: s.Reason, Message: s.Message}
}

// refusedUpgrade is the answer of the cluster to an exec it did not start. The
// words of the API server and of the kubelet behind it reach the client; a page of
// something between does not.
func refusedUpgrade(res *http.Response) error {
	e := &StatusError{Code: res.StatusCode}
	b, _ := io.ReadAll(io.LimitReader(res.Body, maxStatus)) // what came of it
	var s status
	switch mt, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); mt {
	case "application/json":
		_ = json.Unmarshal(b, &s) // one that is none has no message
		e.Reason, e.Message = s.Reason, s.Message
	case "text/plain":
		e.Message = strings.TrimSpace(string(b))
	}
	e.Message = cmp.Or(e.Message, "werbot: the cluster refused the upgrade: "+http.StatusText(res.StatusCode))
	return e
}

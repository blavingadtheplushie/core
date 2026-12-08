package tools

import (
	"errors"
	"net"
	"testing"
)

func TestIsDNSError(t *testing.T) {
	dnsErr := &net.OpError{Op: "dial", Err: errors.New("no such host")}
	if !isDNSError(dnsErr) {
		t.Error("dial no such host should be a DNS error")
	}
	if !isDNSError(errors.New("Get \"https://x.fr\": dial tcp: lookup x.fr on 10.0.10.1:53: no such host")) {
		t.Error("wrapped lookup error should be a DNS error")
	}
	if isDNSError(errors.New("connection refused")) {
		t.Error("connection refused is not a DNS error")
	}
	if isDNSError(errors.New("context deadline exceeded")) {
		t.Error("timeout is not a DNS error")
	}
}

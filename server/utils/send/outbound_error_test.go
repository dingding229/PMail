package send

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/textproto"
	"os"
	"syscall"
	"testing"
	"time"
)

type dualStackFixture struct{}

func (dualStackFixture) LookupMX(context.Context, string) ([]*net.MX, error) {
	return []*net.MX{{Host: "mx.example.net.", Pref: 10}}, nil
}
func (dualStackFixture) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("2a00:1450:4025:c01::1a"), netip.MustParseAddr("142.250.110.26")}, nil
}

// A host without an IPv6 route must not report "network is unreachable"
// when the IPv4 server gave a real answer, and IPv4 is tried first.
func TestOutboundPrefersIPv4AndKeepsServerReply(t *testing.T) {
	var attempts []string
	policy := Outbound{Resolver: dualStackFixture{}, TLSRequired: map[string]bool{}, Dial: func(_ context.Context, _ string, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if address[0] == '[' {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
		}
		srv, client := net.Pipe()
		go func() {
			defer srv.Close()
			_ = srv.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = fmt.Fprint(srv, "451 4.3.2 Try again later\r\n")
		}()
		return client, nil
	}}
	err := policy.deliver(context.Background(), "example.net", "sender@example.test", "example.test", []string{"rcpt@example.net"}, []byte("x"))
	var reply *textproto.Error
	if !errors.As(err, &reply) || reply.Code != 451 {
		t.Fatalf("got %v, want the 451 reply", err)
	}
	if len(attempts) != 2 || attempts[0] != "142.250.110.26:25" {
		t.Fatalf("dial order %v, want IPv4 first", attempts)
	}
}

func TestMoreSpecificError(t *testing.T) {
	unreachable := &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	reply := &textproto.Error{Code: 450, Msg: "busy"}
	if got := moreSpecific(reply, unreachable); got != reply {
		t.Fatalf("unreachable replaced reply: %v", got)
	}
	if got := moreSpecific(unreachable, errors.New("timeout")); got.Error() != "timeout" {
		t.Fatalf("connection error should replace unreachable: %v", got)
	}
}

type fallbackMXFixture struct{}

func (fallbackMXFixture) LookupMX(context.Context, string) ([]*net.MX, error) {
	return []*net.MX{{Host: "mx1.example.net.", Pref: 10}, {Host: "mx2.example.net.", Pref: 20}}, nil
}

func (fallbackMXFixture) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if host == "mx1.example.net." {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
}

func TestOutboundKeepsMXFallbackForGraylisting(t *testing.T) {
	for _, line := range []string{"450 4.7.0 temporary policy", "451 4.7.1 retry later", "452 4.7.650 GREYLISTED"} {
		t.Run(line, func(t *testing.T) {
			var attempts []string
			policy := Outbound{Resolver: fallbackMXFixture{}, Dial: func(_ context.Context, _, address string) (net.Conn, error) {
				attempts = append(attempts, address)
				if len(attempts) > 1 {
					return nil, syscall.ENETUNREACH
				}
				server, client := net.Pipe()
				go func() {
					defer server.Close()
					_, _ = fmt.Fprint(server, line+"\r\n")
				}()
				return client, nil
			}}
			err := policy.deliver(t.Context(), "example.net", "sender@example.test", "example.test", []string{"rcpt@example.net"}, nil)
			var reply *textproto.Error
			if len(attempts) != 2 || attempts[1] != "1.1.1.1:25" || !errors.As(err, &reply) {
				t.Fatalf("expected SMTP reply and a fallback address: attempts=%v err=%v", attempts, err)
			}
		})
	}
}

package gateway_test

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	_ "github.com/werbot/werbot/internal/gateway/esconnector"
	_ "github.com/werbot/werbot/internal/gateway/kubeproxy"
	_ "github.com/werbot/werbot/internal/gateway/mcpconnector"
	_ "github.com/werbot/werbot/internal/gateway/mongoconnector"
	_ "github.com/werbot/werbot/internal/gateway/mysqlconnector"
	_ "github.com/werbot/werbot/internal/gateway/pgconnector"
	_ "github.com/werbot/werbot/internal/gateway/redisconnector"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
	_ "github.com/werbot/werbot/internal/gateway/siteconnector"
	_ "github.com/werbot/werbot/internal/gateway/sshconnector"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	_ "github.com/werbot/werbot/internal/gateway/tcpconnector"
	_ "github.com/werbot/werbot/internal/gateway/telnetconnector"
	"github.com/werbot/werbot/internal/gateway/telnettest"
	_ "github.com/werbot/werbot/internal/gateway/udpconnector"
)

const endPassword = "werbot-end-secret-31ab" //nolint:gosec // a test password

func endCases() []endCase {
	return []endCase{
		{typ: "tcp", kind: gateway.KindStream, target: tcpTarget},
		{typ: "udp", kind: gateway.KindDatagram, target: udpTarget},
		{typ: "postgres", kind: gateway.KindStream, target: postgresTarget},
		{typ: "mysql", kind: gateway.KindStream, target: mysqlTarget},
		{typ: "mongodb", kind: gateway.KindStream, target: mongoTarget},
		{typ: "redis", kind: gateway.KindStream, target: redisTarget},
		{typ: "elasticsearch", kind: gateway.KindStream, target: elasticTarget},
		{typ: "mcp", kind: gateway.KindStream, target: mcpTarget},
		{typ: "site", kind: gateway.KindHTTP, target: siteTarget},
		{typ: "site", kind: gateway.KindStream, target: siteTarget},
		{typ: "kubernetes", kind: gateway.KindHTTP, target: kubeTarget},
		{typ: "kubernetes", kind: gateway.KindStream, target: kubeTarget},
		{typ: "telnet", kind: gateway.KindTerminal, target: telnetTarget("")},
		{typ: "telnet", kind: gateway.KindStream, target: telnetTarget("port")},
		{typ: "ssh", kind: gateway.KindTerminal, target: sshShell},
		{typ: "ssh", kind: gateway.KindExec, target: sshExec},
		{typ: "ssh", kind: gateway.KindExec, name: "sftp", target: sshSFTP},
		{typ: "ssh", kind: gateway.KindStream, name: "forward", target: sshForward},
		{typ: "ssh", kind: gateway.KindStream, name: "remote forward", target: sshRemoteForward},
	}
}

// resource sets the resource of s, with endPassword as its password.
func resource(s *gateway.Session, typ string, cfg map[string]any) {
	s.Resource.Type, s.Resource.Config = typ, config(cfg)
	s.Secret = gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(endPassword)}
}

// serveTCP serves each connection of a target with handle.
func serveTCP(t *testing.T, handle func(c net.Conn)) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); handle(c) }()
		}
	}()
	return ln.Addr().String()
}

// flood sends without end once it got a byte.
func flood(c net.Conn) {
	if _, err := c.Read(make([]byte, 1)); err != nil {
		return
	}
	_, _ = io.Copy(c, connectortest.Endless{})
}

func tcpSession(s *gateway.Session, host string, port uint32) {
	resource(s, "tcp", map[string]any{"host": host, "ports": []any{map[string]any{"port": port}}})
	s.Target = net.JoinHostPort(host, strconv.Itoa(int(port)))
}

func tcpTarget(t *testing.T) endTarget {
	return endTarget{addr: serveTCP(t, flood), session: tcpSession, request: []byte("go\n")}
}

func udpTarget(t *testing.T) endTarget {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		b := make([]byte, 1500)
		for n, from, err := c.ReadFrom(b); err == nil; n, from, err = c.ReadFrom(b) {
			for range 20 {
				_, _ = c.WriteTo(b[:n], from)
			}
		}
	}()
	return endTarget{request: []byte("go"), session: func(s *gateway.Session, _ string, _ uint32) {
		host, port := splitAddr(t, c.LocalAddr().String())
		tcpSession(s, host, port)
		s.Resource.Type = "udp"
	}}
}

// telnetTarget is the device through a terminal, or through its port.
func telnetTarget(port string) func(t *testing.T) endTarget {
	return func(t *testing.T) endTarget {
		srv := telnettest.Start(t, endPassword)
		return endTarget{addr: srv.Addr, request: []byte("probe\r"),
			session: func(s *gateway.Session, host string, p uint32) {
				resource(s, "telnet", map[string]any{"host": host, "port": p, "login": telnettest.Login})
				s.Target = port
				if port != "" {
					s.Target = net.JoinHostPort(host, strconv.Itoa(int(p)))
				}
			},
			greet: func(t *testing.T, f *front) { readUntil(t, f, "$ ") }} // logged in
	}
}

// readUntil reads output of the session until it ends with text.
func readUntil(t *testing.T, f *front, text string) {
	t.Helper()
	var got []byte
	for b := make([]byte, 1); !bytes.HasSuffix(got, []byte(text)); got = append(got, b...) {
		_, err := f.user.Read(b)
		require.NoError(t, err)
	}
}

func sshSession(edit func(s *gateway.Session)) func(s *gateway.Session, host string, port uint32) {
	return func(s *gateway.Session, host string, port uint32) {
		resource(s, "ssh", map[string]any{"host": host, "port": port, "login": "root", "portForwarding": true})
		if edit != nil {
			edit(s)
		}
	}
}

func sshShell(t *testing.T) endTarget {
	return endTarget{addr: sshtest.StartTarget(t, endPassword, nil).Addr, session: sshSession(nil), request: []byte("probe\r")}
}

func sshExec(t *testing.T) endTarget {
	return endTarget{addr: sshtest.StartTarget(t, endPassword, nil).Addr, request: []byte("probe\n"),
		session: sshSession(func(s *gateway.Session) { s.Command, s.Exec.Command = "cat", "cat" })}
}

func sshSFTP(t *testing.T) endTarget {
	sshtest.SFTPServer(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return endTarget{addr: sshtest.StartTarget(t, endPassword, nil, sshtest.SFTP(home)).Addr,
		request: []byte{0, 0, 0, 10, 7, 0, 0, 0, 99, 0, 0, 0, 1, 'f'}, // LSTAT of "f"
		greet: func(t *testing.T, f *front) {
			c, err := sftptest.NewClient(f.user)
			require.NoError(t, err)
			_, err = c.Open("f", 0x2|0x8) // write, create
			require.NoError(t, err)
		},
		session: sshSession(func(s *gateway.Session) {
			s.Command, s.Exec.Command = connector.SFTPCommand, connector.SFTPCommand
		})}
}

func sshForward(t *testing.T) endTarget {
	far := serveTCP(t, flood)
	return endTarget{addr: sshtest.StartTarget(t, endPassword, nil).Addr, request: []byte("go\n"),
		session: sshSession(func(s *gateway.Session) { s.Target = far })}
}

func sshRemoteForward(t *testing.T) endTarget {
	tg := sshtest.StartTarget(t, endPassword, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port := splitAddr(t, ln.Addr().String())
	require.NoError(t, ln.Close())
	ready := make(chan struct{})
	return endTarget{addr: tg.Addr, request: []byte("go\n"),
		session: sshSession(func(s *gateway.Session) {
			f := s.Stream.(*front)
			s.Stream, s.Target = nil, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
			s.RemoteForward = &gateway.RemoteForward{BindHost: "127.0.0.1", BindPort: port, Ready: func() { close(ready) },
				Open: func(string, uint32) (io.ReadWriteCloser, error) { return f, nil }}
		}),
		greet: func(t *testing.T, _ *front) { // a connection to the port at the target
			<-ready
			c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })
			go flood(c)
		}}
}

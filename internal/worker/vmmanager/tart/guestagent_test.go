package tart //nolint:testpackage // exercises the unexported dialer with a fake guest agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	guestagent "github.com/cirruslabs/tart-guest-agent/pkg/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const testNetwork = "tcp"

// fakeGuestAgent stands in for the Tart Guest Agent behind a VM's control socket: it runs the
// command on this host, with PATH set to relayPath when that's not empty.
type fakeGuestAgent struct {
	guestagent.UnimplementedAgentServer

	relayPath string
}

func (agent *fakeGuestAgent) Exec(stream guestagent.Agent_ExecServer) error {
	request, err := stream.Recv()
	if err != nil {
		return err
	}

	command := request.GetCommand()
	//nolint:gosec // the fake agent runs the relay the test asked for
	cmd := exec.CommandContext(stream.Context(), command.GetName(), command.GetArgs()...)
	if agent.relayPath != "" {
		cmd.Env = []string{"PATH=" + agent.relayPath}
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}

	var sendMtx sync.Mutex
	cmd.Stdout = writerFunc(func(data []byte) error {
		sendMtx.Lock()
		defer sendMtx.Unlock()

		return stream.Send(&guestagent.ExecResponse{Type: &guestagent.ExecResponse_StandardOutput{
			StandardOutput: &guestagent.IOChunk{Data: data},
		}})
	})
	cmd.Stderr = writerFunc(func(data []byte) error {
		sendMtx.Lock()
		defer sendMtx.Unlock()

		return stream.Send(&guestagent.ExecResponse{Type: &guestagent.ExecResponse_StandardError{
			StandardError: &guestagent.IOChunk{Data: data},
		}})
	})

	if err := cmd.Start(); err != nil {
		return err
	}

	go func() {
		defer stdin.Close()

		for {
			request, err := stream.Recv()
			if err != nil {
				return
			}

			if _, err := stdin.Write(request.GetStandardInput().GetData()); err != nil {
				return
			}
		}
	}()

	var exitError *exec.ExitError
	if err := cmd.Wait(); err != nil && !errors.As(err, &exitError) {
		return err
	}

	return stream.Send(&guestagent.ExecResponse{Type: &guestagent.ExecResponse_Exit_{
		Exit: &guestagent.ExecResponse_Exit{Code: int32(cmd.ProcessState.ExitCode())},
	}})
}

type writerFunc func(data []byte) error

func (fn writerFunc) Write(data []byte) (int, error) {
	if err := fn(bytes.Clone(data)); err != nil {
		return 0, err
	}

	return len(data), nil
}

// fakeControlSocket serves a fakeGuestAgent and returns its control socket.
func fakeControlSocket(t *testing.T, relayPath string) string {
	t.Helper()

	var listenConfig net.ListenConfig

	path := filepath.Join(t.TempDir(), "control.sock")
	//nolint:usetesting // t.TempDir() can be too long to bind a socket in
	short, err := os.MkdirTemp("/tmp", "orchard-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(short) })

	listener, err := listenConfig.Listen(context.Background(), "unix", filepath.Join(short, "s"))
	require.NoError(t, err)
	require.NoError(t, os.Symlink(filepath.Join(short, "s"), path))

	server := grpc.NewServer()
	guestagent.RegisterAgentServer(server, &fakeGuestAgent{relayPath: relayPath})

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	return path
}

// listenLoopback listens on a free 127.0.0.1 port.
func listenLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), testNetwork, "127.0.0.1:0")
	require.NoError(t, err)

	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)

	return listener, addr.Port
}

// echoServer answers each line on 127.0.0.1 with "echo: <line>".
func echoServer(t *testing.T) int {
	t.Helper()

	listener, port := listenLoopback(t)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close()

				scanner := bufio.NewScanner(conn)
				for scanner.Scan() {
					if _, err := io.WriteString(conn, "echo: "+scanner.Text()+"\n"); err != nil {
						return
					}
				}
			}()
		}
	}()

	return port
}

// pathWithout links only the named programs into a fresh directory, for a relay with no nc.
func pathWithout(t *testing.T, programs ...string) string {
	t.Helper()

	dir := t.TempDir()
	for _, program := range programs {
		resolved, err := exec.LookPath(program)
		if err != nil {
			t.Skipf("%s not available: %v", program, err)
		}
		require.NoError(t, os.Symlink(resolved, filepath.Join(dir, program)))
	}

	return dir
}

func TestGuestAgentDialerRelaysToGuestLoopback(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"perl": func(t *testing.T) string {
			if _, err := exec.LookPath("perl"); err != nil {
				t.Skip("perl not available")
			}

			return ""
		},
		"nc": func(t *testing.T) string {
			return pathWithout(t, "nc")
		},
		"bash fallback": func(t *testing.T) string {
			return pathWithout(t, "bash", "cat")
		},
	}

	for name, relayPath := range cases {
		t.Run(name, func(t *testing.T) {
			port := echoServer(t)
			socket := fakeControlSocket(t, relayPath(t))

			// The host part is ignored: the relay always dials the guest's loopback
			conn, err := dialGuestAgent(context.Background(), socket, "vm-1", testNetwork,
				net.JoinHostPort("192.168.64.49", strconv.Itoa(port)))
			require.NoError(t, err)
			defer conn.Close()

			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

			reader := bufio.NewReader(conn)
			for _, line := range []string{"hello", "world"} {
				_, err := io.WriteString(conn, line+"\n")
				require.NoError(t, err)

				reply, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, "echo: "+line+"\n", reply)
			}

			require.Equal(t, "vm-1:"+strconv.Itoa(port), conn.RemoteAddr().String())
		})
	}
}

func TestGuestAgentDialerReportsRelayFailure(t *testing.T) {
	// Nothing listens on this port once the listener is closed
	listener, port := listenLoopback(t)
	require.NoError(t, listener.Close())

	socket := fakeControlSocket(t, pathWithout(t, "bash", "cat"))

	conn, err := dialGuestAgent(context.Background(), socket, "vm-1", testNetwork,
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))

	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, ErrGuestAgentTransport)
	require.ErrorContains(t, err, "to vm-1 port "+strconv.Itoa(port))
}

func TestGuestAgentDialerRejectsBadAddresses(t *testing.T) {
	for _, tc := range []struct{ network, addr, want string }{
		{"udp", "127.0.0.1:22", "unsupported network"},
		{testNetwork, "127.0.0.1", "missing port"},
		{testNetwork, "127.0.0.1:0", "invalid port"},
		{testNetwork, "127.0.0.1:22;reboot", "invalid port"},
	} {
		_, err := dialGuestAgent(context.Background(), "/nonexistent/control.sock", "vm-1", tc.network, tc.addr)
		require.ErrorIs(t, err, ErrGuestAgentTransport)
		require.Contains(t, err.Error(), tc.want, "%s %s", tc.network, tc.addr)
	}
}

func TestGuestAgentConnCloseEndsRelay(t *testing.T) {
	port := echoServer(t)
	socket := fakeControlSocket(t, pathWithout(t, "bash", "cat"))

	conn, err := dialGuestAgent(context.Background(), socket, "vm-1", testNetwork,
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)

	relay, ok := conn.(*guestAgentConn)
	require.True(t, ok)

	require.NoError(t, conn.Close())
	require.NoError(t, conn.Close())

	select {
	case <-relay.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the relay is still running after Close")
	}
}

// requestThenResponseServer reads a request until its client half-closes, then answers and
// closes, like an HTTP/1.0 server or a one-shot RPC.
func requestThenResponseServer(t *testing.T) int {
	t.Helper()

	listener, port := listenLoopback(t)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go func() {
				defer conn.Close()

				request, err := io.ReadAll(conn)
				if err != nil {
					return
				}
				_, _ = io.WriteString(conn, "got: "+string(request))
			}()
		}
	}()

	return port
}

// closingServer answers once and closes, without waiting for the client.
func closingServer(t *testing.T) int {
	t.Helper()

	listener, port := listenLoopback(t)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			_, _ = io.WriteString(conn, "bye\n")
			_ = conn.Close()
		}
	}()

	return port
}

func relayCases(t *testing.T) map[string]string {
	t.Helper()

	cases := map[string]string{"bash fallback": pathWithout(t, "bash", "cat")}
	if _, err := exec.LookPath("perl"); err == nil {
		cases["perl"] = ""
	}

	return cases
}

func TestGuestAgentConnHalfCloseKeepsTheResponse(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl not available")
	}

	port := requestThenResponseServer(t)
	conn, err := dialGuestAgent(context.Background(), fakeControlSocket(t, ""), "vm-1", testNetwork,
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err = io.WriteString(conn, "ping")
	require.NoError(t, err)

	halfCloser, ok := conn.(interface{ CloseWrite() error })
	require.True(t, ok, "guest agent connections must support half-close")
	require.NoError(t, halfCloser.CloseWrite())

	response, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.Equal(t, "got: ping", string(response))
}

func TestGuestAgentConnEndsWhenTheGuestCloses(t *testing.T) {
	for name, relayPath := range relayCases(t) {
		t.Run(name, func(t *testing.T) {
			port := closingServer(t)
			conn, err := dialGuestAgent(context.Background(), fakeControlSocket(t, relayPath), "vm-1", testNetwork,
				net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			require.NoError(t, err)
			defer conn.Close()

			// The client never closes its side: the guest closing must still end the read
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

			response, err := io.ReadAll(conn)
			require.NoError(t, err)
			require.Equal(t, "bye\n", string(response))
		})
	}
}

// TestGuestAgentConnCarriesBigTransfersBothWays sends more than "tart exec" survived (its connection
// broke 10 to 30 MB into every copy) while as much comes back.
func TestGuestAgentConnCarriesBigTransfersBothWays(t *testing.T) {
	listener, port := listenLoopback(t)
	defer listener.Close()

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		_, _ = io.Copy(conn, conn)
	}()

	conn, err := dialGuestAgent(context.Background(), fakeControlSocket(t, ""), "vm-1", testNetwork,
		net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Minute)))

	sent := make([]byte, 64<<20)
	_, err = rand.Read(sent)
	require.NoError(t, err)

	go func() { _, _ = conn.Write(sent) }()

	received := make([]byte, len(sent))
	_, err = io.ReadFull(conn, received)
	require.NoError(t, err)
	require.True(t, bytes.Equal(sent, received), "the data came back changed")
}

func TestGuestAgentDialerReportsAnUnreachableAgent(t *testing.T) {
	_, err := dialGuestAgent(context.Background(), filepath.Join(t.TempDir(), "control.sock"), "vm-1",
		testNetwork, "127.0.0.1:22")
	require.ErrorIs(t, err, ErrGuestAgentTransport)
	require.ErrorContains(t, err, "to vm-1 port 22")
}

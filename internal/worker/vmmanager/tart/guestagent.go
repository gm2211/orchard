package tart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/cirruslabs/orchard/internal/dialer"
	"github.com/cirruslabs/orchard/internal/worker/ondiskname"
	"github.com/cirruslabs/orchard/internal/worker/socketalias"
	guestagent "github.com/cirruslabs/tart-guest-agent/pkg/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// guestAgentRelay runs inside the guest and joins its standard streams to 127.0.0.1:$1 ($2 is
// guestAgentPerlRelay).
//
// It prefers perl (every macOS guest has /usr/bin/perl): standard input's EOF becomes a
// shutdown(SHUT_WR) on the socket, so a client that half-closes after its request still gets the
// response, and the relay exits as soon as the guest's service closes the socket, so the host
// reads EOF then. Without perl it uses nc, and then bash's /dev/tcp, which can't half-close; the
// bash relay still exits when the service closes, which is when the agent reports the end.
const guestAgentRelay = `p="$1"
if command -v perl >/dev/null 2>&1; then exec perl -e "$2" "$p"; fi
if command -v nc >/dev/null 2>&1; then exec nc 127.0.0.1 "$p"; fi
exec bash -c 'exec 3<>"/dev/tcp/127.0.0.1/$1" 4<&0 || exit 1
cat <&4 >&3 & w=$!; cat <&3; kill "$w" 2>/dev/null; exit 0' bash "$p"`

// guestAgentPerlRelay is the perl relay: a child copies the socket to standard output, the parent
// copies standard input to the socket and then shuts down its write side. The parent exits when
// the child does, so the relay's standard output closes once the guest's service closes.
const guestAgentPerlRelay = `use strict; use IO::Socket::INET;
my $s = IO::Socket::INET->new(PeerAddr => "127.0.0.1", PeerPort => $ARGV[0], Proto => "tcp")
  or die "connect to 127.0.0.1:$ARGV[0]: $!\n";
my $pid = fork(); die "fork: $!\n" unless defined $pid;
sub copy { my ($in, $out) = @_; my $b;
  while (1) { my $n = sysread($in, $b, 65536); return unless $n;
    my $o = 0; while ($o < $n) { my $w = syswrite($out, $b, $n - $o, $o); return unless defined $w; $o += $w } } }
if ($pid == 0) { close STDIN; copy($s, \*STDOUT); exit 0 }
close STDOUT; $SIG{CHLD} = sub { exit 0 };
copy(\*STDIN, $s); shutdown($s, 1); waitpid($pid, 0); exit 0;`

// guestAgentStderrLimit caps how much of the relay's standard error a connection keeps for its
// error message.
const guestAgentStderrLimit = 4096

// guestAgentExitWait is how long a read that hit EOF waits for the relay's exit status, so a relay
// that failed reports why instead of a bare EOF.
const guestAgentExitWait = time.Second

// guestAgentWindow limits the guest's output in flight, to work around the VirtIO socket device
// losing data, as base.VM's startup script does.
const guestAgentWindow = 64 * 1024

// guestAgentChunk is the most standard input one message carries.
const guestAgentChunk = 32 * 1024

// ErrGuestAgentTransport wraps every error the guest agent transport reports.
var ErrGuestAgentTransport = errors.New("guest agent transport")

var errGuestAgentRelayExit = errors.New("the relay in the guest failed")

// GuestAgentDialer reaches a port of the Tart VM odn through the Tart Guest Agent, over the VM's
// control socket, instead of the network: the worker then needs no macOS Local Network permission
// and the guest's services may listen on loopback only. The host in the dialed address is ignored;
// the port is dialed on the guest's 127.0.0.1.
//
// It speaks to the agent itself rather than run "tart exec": with Tart 2.43.0 that command's
// connection broke ("Transport became inactive") 10 to 30 MB into every copy, in either
// direction and at any speed tried, while the agent's own API carried them all.
func GuestAgentDialer(odn ondiskname.OnDiskName) dialer.DialFunc {
	return dialer.DialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		path, err := odn.ControlSocketPath()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrGuestAgentTransport, err)
		}

		return dialGuestAgent(ctx, path, odn.String(), network, addr)
	})
}

func dialGuestAgent(ctx context.Context, controlSocket, vmName, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("%w: unsupported network %q", ErrGuestAgentTransport, network)
	}

	_, portRaw, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGuestAgentTransport, err)
	}

	port, err := strconv.ParseUint(portRaw, 10, 16)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("%w: invalid port %q", ErrGuestAgentTransport, portRaw)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	client, err := grpc.NewClient("passthrough:///tart-guest-agent",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStaticStreamWindowSize(guestAgentWindow),
		grpc.WithStaticConnWindowSize(guestAgentWindow),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return socketalias.DialContext(ctx, controlSocket)
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGuestAgentTransport, err)
	}

	// The relay outlives ctx's cancellation, which only bounds dialing: Close is what ends it
	relayCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopCanceling := context.AfterFunc(ctx, cancel)

	stream, err := startGuestAgentRelay(relayCtx, client, uint16(port))
	if !stopCanceling() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		_ = client.Close()

		return nil, fmt.Errorf("%w to %s port %d: %w", ErrGuestAgentTransport, vmName, port, err)
	}

	conn, err := newGuestAgentConn(vmName, uint16(port), stream, func() {
		cancel()
		_ = client.Close()
	})
	if err != nil {
		cancel()
		_ = client.Close()

		return nil, err
	}

	return conn, nil
}

//nolint:ireturn // the generated client only exposes the stream as an interface
func startGuestAgentRelay(
	ctx context.Context,
	client *grpc.ClientConn,
	port uint16,
) (guestagent.Agent_ExecClient, error) {
	stream, err := guestagent.NewAgentClient(client).Exec(ctx)
	if err != nil {
		return nil, err
	}

	if err := stream.Send(&guestagent.ExecRequest{
		Type: &guestagent.ExecRequest_Command_{
			Command: &guestagent.ExecRequest_Command{
				Name: "/bin/sh",
				Args: []string{
					"-c", guestAgentRelay, "sh", strconv.FormatUint(uint64(port), 10), guestAgentPerlRelay,
				},
				Interactive: true,
			},
		},
	}); err != nil {
		return nil, err
	}

	return stream, nil
}

// guestAgentConn is a connection to a guest port relayed by a process in the guest. Pipes join it
// to that process's stream, for their deadlines and their half-close.
type guestAgentConn struct {
	vmName string
	port   uint16

	stdin  *os.File
	stdout *os.File
	stderr limitedBuffer
	hangUp func()

	done    chan struct{}
	exitErr error

	closeOnce sync.Once
}

func newGuestAgentConn(
	vmName string,
	port uint16,
	stream guestagent.Agent_ExecClient,
	hangUp func(),
) (*guestAgentConn, error) {
	stdinRead, stdinWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = stdinWrite.Close()

		return nil, err
	}

	conn := &guestAgentConn{
		vmName: vmName,
		port:   port,
		stdin:  stdinWrite,
		stdout: stdoutRead,
		hangUp: hangUp,
		done:   make(chan struct{}),
	}

	go sendGuestAgentInput(stream, stdinRead)

	go func() {
		conn.exitErr = conn.receive(stream, stdoutWrite)
		close(conn.done)
		// A writer gets EPIPE from here on, and a reader the end of the output
		hangUp()
		_ = stdinRead.Close()
		_ = stdoutWrite.Close()
	}()

	return conn, nil
}

// sendGuestAgentInput sends what the connection writes until it stops writing, and then ends the
// relay's standard input. An error needs no report: the receiving side gets it too.
func sendGuestAgentInput(stream guestagent.Agent_ExecClient, stdin io.Reader) {
	chunk := make([]byte, guestAgentChunk)

	for {
		n, err := stdin.Read(chunk)
		if n > 0 {
			if stream.Send(&guestagent.ExecRequest{
				Type: &guestagent.ExecRequest_StandardInput{
					// A message may still be on its way out after Send returns
					StandardInput: &guestagent.IOChunk{Data: bytes.Clone(chunk[:n])},
				},
			}) != nil {
				return
			}
		}

		if err != nil {
			_ = stream.CloseSend()

			return
		}
	}
}

// receive passes on the relay's output until the relay exits, and says why it failed, if it did.
func (conn *guestAgentConn) receive(stream guestagent.Agent_ExecClient, stdout io.Writer) error {
	for {
		response, err := stream.Recv()
		if err != nil {
			return err
		}

		switch result := response.GetType().(type) {
		case *guestagent.ExecResponse_StandardOutput:
			if _, err := stdout.Write(result.StandardOutput.GetData()); err != nil {
				return err
			}
		case *guestagent.ExecResponse_StandardError:
			_, _ = conn.stderr.Write(result.StandardError.GetData())
		case *guestagent.ExecResponse_Exit_:
			if code := result.Exit.GetCode(); code != 0 {
				return fmt.Errorf("%w: exit status %d", errGuestAgentRelayExit, code)
			}

			return nil
		}
	}
}

func (conn *guestAgentConn) Read(b []byte) (int, error) {
	n, err := conn.stdout.Read(b)
	if errors.Is(err, io.EOF) {
		if relayErr := conn.relayError(); relayErr != nil {
			return n, relayErr
		}
	}

	return n, err
}

// relayError describes why the relay failed, once it has ended.
func (conn *guestAgentConn) relayError() error {
	select {
	case <-conn.done:
	case <-time.After(guestAgentExitWait):
		return nil
	}

	if conn.exitErr == nil {
		return nil
	}

	if stderr := bytes.TrimSpace(conn.stderr.Bytes()); len(stderr) > 0 {
		return fmt.Errorf("%w to %s port %d: %w: %s", ErrGuestAgentTransport, conn.vmName, conn.port, conn.exitErr, stderr)
	}

	return fmt.Errorf("%w to %s port %d: %w", ErrGuestAgentTransport, conn.vmName, conn.port, conn.exitErr)
}

func (conn *guestAgentConn) Write(b []byte) (int, error) {
	return conn.stdin.Write(b)
}

// CloseWrite ends the relay's standard input, which the guest's relay turns into a half-close
// of its socket, so the proxy keeps reading the response of a client that half-closed.
func (conn *guestAgentConn) CloseWrite() error {
	return conn.stdin.Close()
}

func (conn *guestAgentConn) Close() error {
	conn.closeOnce.Do(func() {
		_ = conn.stdin.Close()
		conn.hangUp()
		_ = conn.stdout.Close()
	})

	return nil
}

func (conn *guestAgentConn) LocalAddr() net.Addr {
	return guestAgentAddr("worker")
}

func (conn *guestAgentConn) RemoteAddr() net.Addr {
	return guestAgentAddr(net.JoinHostPort(conn.vmName, strconv.Itoa(int(conn.port))))
}

func (conn *guestAgentConn) SetDeadline(t time.Time) error {
	return errors.Join(conn.stdout.SetReadDeadline(t), conn.stdin.SetWriteDeadline(t))
}

func (conn *guestAgentConn) SetReadDeadline(t time.Time) error {
	return conn.stdout.SetReadDeadline(t)
}

func (conn *guestAgentConn) SetWriteDeadline(t time.Time) error {
	return conn.stdin.SetWriteDeadline(t)
}

type guestAgentAddr string

func (addr guestAgentAddr) Network() string { return "guest-agent" }
func (addr guestAgentAddr) String() string  { return string(addr) }

// limitedBuffer keeps the first guestAgentStderrLimit bytes written to it.
type limitedBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (lb *limitedBuffer) Write(p []byte) (int, error) {
	lb.mtx.Lock()
	defer lb.mtx.Unlock()

	if room := guestAgentStderrLimit - lb.buf.Len(); room > 0 {
		lb.buf.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

func (lb *limitedBuffer) Bytes() []byte {
	lb.mtx.Lock()
	defer lb.mtx.Unlock()

	return bytes.Clone(lb.buf.Bytes())
}

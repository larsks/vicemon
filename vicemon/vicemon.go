// Package vicemon is a client for the binary monitor protocol of the VICE
// Commodore emulator.
//
// Start VICE with the binary monitor enabled, for example:
//
//	x64sc -binarymonitor
//
// then connect to it:
//
//	mon := vicemon.New()
//	if err := mon.Connect(ctx); err != nil {
//		return err
//	}
//	defer mon.Close()
//
//	screen, err := mon.ReadMemory(ctx, 0x0400, 1000)
//
// # Execution state
//
// Every command, even Ping, stops the emulated machine if it is running. It
// stays stopped until Continue (or another command that resumes execution) is
// called or the connection is closed. To access a running program without leaving
// it stopped, use DoAndContinue, ReadMemoryAndContinue or
// WriteMemoryAndContinue.
//
// VICE serves one binary monitor client at a time. Connecting while another
// client is active succeeds, but commands then get no reply and time out.
//
// # Events
//
// VICE reports stops, resumes and checkpoint hits asynchronously. Use Subscribe
// to receive them, or methods such as ContinueAndWait which resume execution
// and wait for the machine to stop again.
package vicemon

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"sync"
	"time"
)

const (
	// DefaultAddress is the monitor address used unless WithMonitorAddress is
	// called. It matches the default of VICE.
	DefaultAddress = "localhost:6502"

	// DefaultTimeout is the command timeout used unless WithTimeout is called.
	DefaultTimeout = 10 * time.Second
)

// ViceMon is a client for the VICE binary monitor. Create one with New.
//
// The With methods must be called before Connect. All other methods are safe
// for concurrent use.
type ViceMon struct {
	address string
	timeout time.Duration

	mu   sync.Mutex
	sess *session
}

// New returns a client for the monitor at DefaultAddress. It does not connect;
// call Connect once the client is configured.
func New() *ViceMon {
	return &ViceMon{address: DefaultAddress, timeout: DefaultTimeout}
}

// WithMonitorAddress sets the host:port address of the monitor and returns v.
func (v *ViceMon) WithMonitorAddress(address string) *ViceMon {
	v.address = address
	return v
}

// WithTimeout sets the time limit for connecting and for each command, and
// returns v. It applies only when the context passed to a method has no
// deadline of its own. A value of zero or less disables the limit.
func (v *ViceMon) WithTimeout(timeout time.Duration) *ViceMon {
	v.timeout = timeout
	return v
}

// Connect opens the connection to VICE. A client whose connection was closed or
// lost can be connected again.
func (v *ViceMon) Connect(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sess != nil && v.sess.failure() == nil {
		return ErrAlreadyConnected
	}
	ctx, cancel := v.withTimeout(ctx)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", v.address)
	if err != nil {
		return fmt.Errorf("vicemon: connect: %w", err)
	}
	v.sess = newSession(conn)
	return nil
}

// Close closes the connection, which lets the emulated machine run. Commands in
// progress return ErrClosed. Closing an unconnected client does nothing.
func (v *ViceMon) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sess != nil {
		v.sess.fail(ErrClosed)
		<-v.sess.readerDone
		v.sess = nil
	}
	return nil
}

func (v *ViceMon) session() (*session, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sess == nil {
		return nil, ErrNotConnected
	}
	return v.sess, nil
}

func (v *ViceMon) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok || v.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, v.timeout)
}

// roundTrip sends a command and returns all of its responses. The last one is
// the response that completed the command.
func (v *ViceMon) roundTrip(ctx context.Context, cmd command, body []byte) ([]response, error) {
	sess, err := v.session()
	if err != nil {
		return nil, err
	}
	ctx, cancel := v.withTimeout(ctx)
	defer cancel()
	return sess.roundTrip(ctx, cmd, body)
}

// call sends a command and returns the body of its response.
func (v *ViceMon) call(ctx context.Context, cmd command, body []byte) ([]byte, error) {
	resps, err := v.roundTrip(ctx, cmd, body)
	if err != nil {
		return nil, err
	}
	return resps[len(resps)-1].body, nil
}

// exec sends a command whose response has no interesting content.
func (v *ViceMon) exec(ctx context.Context, cmd command, body []byte) error {
	_, err := v.roundTrip(ctx, cmd, body)
	return err
}

// session is the state of one connection.
type session struct {
	conn       net.Conn
	readerDone chan struct{} // Closed when the read loop has ended.
	dead       chan struct{} // Closed once err is set.

	writeMu sync.Mutex

	mu      sync.Mutex
	err     error // Why the session ended.
	nextID  uint32
	pending map[uint32]*pendingCall
	subs    map[*Subscription]struct{}
}

type pendingCall struct {
	want      uint8 // Type of the final response.
	responses []response
	done      chan struct{}
}

func newSession(conn net.Conn) *session {
	s := &session{
		conn:       conn,
		readerDone: make(chan struct{}),
		dead:       make(chan struct{}),
		pending:    make(map[uint32]*pendingCall),
		subs:       make(map[*Subscription]struct{}),
	}
	go s.readLoop()
	return s
}

func (s *session) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// fail ends the session. Only the first call has an effect.
func (s *session) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return
	}
	s.err = err
	close(s.dead)
	s.conn.Close()
	for sub := range s.subs {
		sub.finish(err)
	}
	clear(s.subs)
}

func (s *session) readLoop() {
	defer close(s.readerDone)
	r := bufio.NewReader(s.conn)
	for {
		resp, err := readResponse(r)
		if err != nil {
			s.fail(fmt.Errorf("vicemon: connection lost: %w", err))
			return
		}
		s.dispatch(resp)
	}
}

func (s *session) dispatch(resp response) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if resp.id == eventID {
		if len(s.subs) > 0 {
			ev := decodeEvent(resp)
			for sub := range s.subs {
				sub.push(ev)
			}
		}
		return
	}
	call := s.pending[resp.id]
	if call == nil {
		return // The caller gave up, or VICE replied twice.
	}
	call.responses = append(call.responses, resp)
	if resp.kind == call.want || resp.kind == respInvalid || resp.code != 0 {
		delete(s.pending, resp.id)
		close(call.done)
	}
}

func (s *session) roundTrip(ctx context.Context, cmd command, body []byte) ([]response, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("vicemon: %s: %w", cmd, err)
	}

	call := &pendingCall{want: cmd.responseType(), done: make(chan struct{})}
	s.mu.Lock()
	if s.err != nil {
		s.mu.Unlock()
		return nil, s.err
	}
	id := s.nextID
	s.nextID++
	if s.nextID == eventID {
		s.nextID = 0
	}
	s.pending[id] = call
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	if err := s.write(ctx, encodeCommand(id, cmd, body)); err != nil {
		return nil, fmt.Errorf("vicemon: %s: %w", cmd, err)
	}

	select {
	case <-call.done:
	case <-ctx.Done():
		return nil, fmt.Errorf("vicemon: %s: %w", cmd, ctx.Err())
	case <-s.dead:
		// The response may have arrived just before the connection ended.
		select {
		case <-call.done:
		default:
			return nil, s.failure()
		}
	}

	last := call.responses[len(call.responses)-1]
	if last.code != 0 {
		return nil, &CommandError{Command: cmd.String(), Code: last.code}
	}
	if last.kind != call.want {
		return nil, fmt.Errorf("%w: unexpected response type 0x%02x to %s", ErrProtocol, last.kind, cmd)
	}
	return call.responses, nil
}

func (s *session) write(ctx context.Context, msg []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// Abort a blocked write when ctx ends.
	aborted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		s.conn.SetWriteDeadline(time.Unix(1, 0))
		close(aborted)
	})
	n, err := s.conn.Write(msg)
	if !stop() {
		<-aborted
		s.conn.SetWriteDeadline(time.Time{})
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if n > 0 || ctx.Err() == nil {
		// VICE cannot resynchronize after a partial command.
		s.fail(fmt.Errorf("vicemon: connection lost: %w", err))
	}
	if cause := s.failure(); cause == ErrClosed {
		return cause
	}
	return err
}

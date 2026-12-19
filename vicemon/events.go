package vicemon

import (
	"context"
	"sync"
)

// Event is a message VICE sends on its own initiative. It is one of
// StoppedEvent, ResumedEvent, RegistersEvent, CheckpointEvent, JamEvent or
// UnknownEvent.
type Event interface{ isEvent() }

// StoppedEvent reports that the machine stopped and the monitor is active.
type StoppedEvent struct {
	PC uint16
}

// ResumedEvent reports that the machine resumed execution.
type ResumedEvent struct {
	PC uint16
}

// RegistersEvent carries the main CPU registers. VICE sends it immediately
// before a StoppedEvent. Use RegistersAvailable to map IDs to names.
type RegistersEvent struct {
	Registers []RegisterValue
}

// CheckpointEvent reports that a checkpoint was hit.
type CheckpointEvent struct {
	Checkpoint Checkpoint
}

// JamEvent reports that the CPU executed a JAM instruction. VICE sends it only
// if the resource JAMAction is 0.
type JamEvent struct {
	// PC is the program counter, or nil if VICE did not send it. VICE 3.10
	// does not; the StoppedEvent that follows has it.
	PC *uint16
}

// UnknownEvent is an event this package does not recognize.
type UnknownEvent struct {
	Type uint8
	Body []byte
}

func (StoppedEvent) isEvent()    {}
func (ResumedEvent) isEvent()    {}
func (RegistersEvent) isEvent()  {}
func (CheckpointEvent) isEvent() {}
func (JamEvent) isEvent()        {}
func (UnknownEvent) isEvent()    {}

func decodeEvent(resp response) Event {
	d := &decoder{buf: resp.body}
	var ev Event
	switch resp.kind {
	case respStopped:
		ev = StoppedEvent{PC: d.u16()}
	case respResumed:
		ev = ResumedEvent{PC: d.u16()}
	case respRegisterInfo:
		ev = RegistersEvent{Registers: d.registers()}
	case respCheckpointInfo:
		ev = CheckpointEvent{Checkpoint: d.checkpoint()}
	case respJam:
		jam := JamEvent{}
		if len(resp.body) >= 2 {
			pc := d.u16()
			jam.PC = &pc
		}
		ev = jam
	}
	if ev == nil || d.short {
		return UnknownEvent{Type: resp.kind, Body: resp.body}
	}
	return ev
}

// Subscription receives events. Events are queued without limit until they are
// read with Next, so a subscription that is no longer needed must be closed.
type Subscription struct {
	sess *session

	mu    sync.Mutex
	queue []Event
	err   error
	wake  chan struct{} // Closed and replaced whenever queue or err changes.
}

// Subscribe starts receiving events. It returns only events that arrive after
// the call, so subscribe before issuing the command that causes them. The
// subscription ends when the connection does.
func (v *ViceMon) Subscribe() (*Subscription, error) {
	sess, err := v.session()
	if err != nil {
		return nil, err
	}
	sub := &Subscription{sess: sess, wake: make(chan struct{})}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.err != nil {
		return nil, sess.err
	}
	sess.subs[sub] = struct{}{}
	return sub, nil
}

// Next returns the next event, waiting for one if necessary. The timeout set
// with WithTimeout does not apply. Once the connection has ended and all queued
// events have been returned, Next returns the reason the connection ended.
func (s *Subscription) Next(ctx context.Context) (Event, error) {
	for {
		s.mu.Lock()
		if len(s.queue) > 0 {
			ev := s.queue[0]
			s.queue[0] = nil
			s.queue = s.queue[1:]
			s.mu.Unlock()
			return ev, nil
		}
		err, wake := s.err, s.wake
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Close ends the subscription and discards queued events.
func (s *Subscription) Close() {
	s.sess.mu.Lock()
	delete(s.sess.subs, s)
	s.sess.mu.Unlock()

	s.finish(ErrClosed)
	s.mu.Lock()
	s.queue = nil
	s.mu.Unlock()
}

func (s *Subscription) push(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, ev)
	s.signal()
}

func (s *Subscription) finish(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
		s.signal()
	}
}

func (s *Subscription) signal() {
	close(s.wake)
	s.wake = make(chan struct{})
}

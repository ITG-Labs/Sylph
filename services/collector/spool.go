package collector

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ITG-Labs/sylph/pkg/telemetry"
)

const spoolLimit = 256 << 20

type spoolState struct {
	HostID                             string
	Generation, Seq, Losses, Permanent uint64
	Fence, Lease                       uint64
	EvictedThrough, Discard, LostSeq   uint64
	Until, ServerUntil, AuthorizedAt   time.Time
	Cursors                            map[string]LogCursor
	Since                              time.Time
	Recent                             []string
	Pending                            *pendingMeasurement `json:",omitempty"`
}

type pendingMeasurement struct {
	First, Last uint64
	At          time.Time
}

type segment struct {
	stream, id, name string
	seq              uint64
	size             int64
	data             []byte
	nextPart         uint64
	resuming         bool
}

type Spool struct {
	mu                   sync.Mutex
	dir                  *os.File
	now                  func() time.Time
	state                spoolState
	queues               map[string][]segment
	limit, reserve, used int64
	fault                error
	logs                 context.Context
	cancelLogs           context.CancelFunc
}

func OpenSpool(dir, host string, generation uint64) (*Spool, error) {
	return openSpool(dir, host, generation, spoolLimit, time.Now)
}

func openSpool(dir, host string, generation uint64, limit int64, now func() time.Time) (*Spool, error) {
	if limit == 0 {
		limit = spoolLimit
	}
	if host == "" || generation == 0 || limit < 3*4096 || limit > spoolLimit {
		return nil, errors.New("invalid spool configuration")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	fd, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	s := &Spool{dir: fd, now: now, limit: limit, reserve: min(256<<10, max(4096, limit/16/4096*4096)), queues: map[string][]segment{}}
	info, err := fd.Stat()
	if err != nil || info.Mode().Perm()&0077 != 0 || syscall.Flock(int(fd.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = fd.Close()
		return nil, errors.New("spool requires an exclusive private directory")
	}
	if err := s.restore(host, generation); err != nil {
		_ = fd.Close()
		return nil, err
	}
	return s, nil
}

func (s *Spool) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fault = os.ErrClosed
	if s.cancelLogs != nil {
		s.cancelLogs()
	}
	return s.dir.Close()
}

func (s *Spool) path(name string) string { return filepath.Join(s.dir.Name(), name) }

func (s *Spool) restore(host string, generation uint64) error {
	files, err := os.ReadDir(s.dir.Name())
	if err != nil {
		return err
	}
	hasState := false
	for _, file := range files {
		name := file.Name()
		if name == ".partial" {
			if err := os.Remove(s.path(name)); err != nil {
				return err
			}
			continue
		}
		info, err := file.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("invalid spool file")
		}
		if name == "state.json" {
			if info.Size() > s.reserve {
				return errors.New("oversized spool state")
			}
			hasState = true
			continue
		}
		parts := strings.Split(name, ".")
		seq, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil || seq == 0 || len(parts) != 5 || len(parts[0]) != 20 || parts[1] != "metrics" && parts[1] != "logs" || parts[4] != "gz" || info.Size() > telemetry.MaxCompressed {
			return errors.New("invalid segment")
		}
		p := segment{seq: seq, stream: parts[1], id: parts[2], name: name, size: charge(info.Size())}
		s.queues[p.stream] = append(s.queues[p.stream], p)
		s.used += p.size
	}
	if hasState {
		data, err := os.ReadFile(s.path("state.json"))
		if err != nil || json.Unmarshal(data, &s.state) != nil {
			return errors.New("invalid spool state")
		}
	}
	if !hasState && s.used == 0 {
		s.state = spoolState{HostID: host, Generation: generation}
	}
	if s.state.HostID != host || s.state.Generation != generation {
		return fmt.Errorf("spool belongs to a different enrollment; review %d pending batches before clearing", len(s.queues["metrics"])+len(s.queues["logs"]))
	}
	for _, q := range s.queues {
		if len(q) > 0 {
			s.state.Seq = max(s.state.Seq, q[len(q)-1].seq)
		}
	}
	if err := s.purge(); err != nil {
		return err
	}
	if err := s.makeRoom(0); err != nil {
		return err
	}
	return s.save()
}

func charge(n int64) int64 { return (n + 4095) / 4096 * 4096 }

func (s *Spool) write(name string, data []byte) error {
	tmp := s.path(".partial")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp, s.path(name)); err != nil {
		return err
	}
	return s.dir.Sync()
}

func (s *Spool) save() error {
	if s.fault != nil {
		return s.fault
	}
	data, err := json.Marshal(s.state)
	if err == nil && int64(len(data)) > s.reserve {
		err = errors.New("spool metadata limit exceeded")
	}
	if err == nil {
		err = s.write("state.json", data)
	}
	s.fault = err
	return err
}

func (s *Spool) Stats() (int64, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used, s.state.Losses
}

func (s *Spool) remove(stream string, index int) error {
	q := s.queues[stream]
	p := q[index]
	if err := os.Remove(s.path(p.name)); err != nil {
		return err
	}
	s.used -= p.size
	if index == 0 {
		s.queues[stream] = q[1:]
	} else {
		s.queues[stream] = slices.Delete(q, index, index+1)
	}
	return nil
}

func (s *Spool) makeRoom(size int64) error {
	available := s.limit - 2*s.reserve
	if size > available {
		s.state.Losses++
		return errors.Join(errors.New("batch exceeds spool capacity"), s.save())
	}
	if s.used+size <= available {
		return nil
	}
	m, l := s.queues["metrics"], s.queues["logs"]
	for need := s.used + size - available; need > 0; {
		var oldest segment
		if len(m) == 0 || len(l) > 0 && l[0].seq < m[0].seq {
			oldest, l = l[0], l[1:]
		} else {
			oldest, m = m[0], m[1:]
		}
		need -= oldest.size
		s.state.EvictedThrough = oldest.seq
		s.state.Losses++
	}
	return s.saveAndPurge()
}

func (p segment) filename(st spoolState) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s:%d:%d:%s:%s:", st.HostID, st.Generation, p.seq, p.stream, p.id)
	h.Write(p.data)
	return fmt.Sprintf("%020d.%s.%s.%x.gz", p.seq, p.stream, p.id, h.Sum(nil))
}

func (s *Spool) Put(b telemetry.Batch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.put(b); err != nil {
		return err
	}
	return s.save()
}

func (s *Spool) put(b telemetry.Batch) error {
	if s.fault != nil {
		return s.fault
	}
	if b.Generation != s.state.Generation || b.Seq != 0 && b.Seq <= s.state.Seq {
		return errors.New("invalid spool generation or sequence")
	}
	if b.Stream == "logs" && !s.state.Until.After(s.now()) {
		return errors.New("log permission required")
	}
	if b.Seq == 0 {
		b.Seq = s.state.Seq + 1
	}
	if b.ID == "" {
		b.ID = rand.Text()
	}
	data, err := telemetry.EncodeBatch(b, s.now())
	if err != nil {
		return err
	}
	p := segment{stream: b.Stream, id: b.ID, seq: b.Seq, data: data, size: charge(int64(len(data)))}
	p.name = p.filename(s.state)
	if err := s.makeRoom(p.size); err != nil {
		return err
	}
	if err := s.write(p.name, p.data); err != nil {
		return err
	}
	p.data = nil
	s.queues[p.stream] = append(s.queues[p.stream], p)
	s.used += p.size
	s.state.Seq = b.Seq
	return nil
}

func (s *Spool) next(stream string, fresh bool) (segment, error) {
	return s.nextSegment(stream, fresh, 0)
}

func (s *Spool) freshMetricIndex(q []segment) int {
	m, newest := s.state.Pending, len(q)-1
	if m == nil || q[newest].seq <= m.Last || m.At.Before(s.now().Add(-30*time.Second)) {
		return newest
	}
	i, found := slices.BinarySearchFunc(q, m.Last, func(p segment, seq uint64) int { return cmp.Compare(p.seq, seq) })
	if !found {
		i--
	}
	if i < 0 || q[i].seq < m.First {
		return newest
	}
	return i
}

func (s *Spool) beginMeasurement(p segment) error {
	z, err := gzip.NewReader(bytes.NewReader(p.data))
	if err != nil {
		return err
	}
	defer z.Close()
	var header struct {
		At       time.Time
		Fragment *telemetry.Fragment
	}
	if err := json.NewDecoder(io.LimitReader(z, telemetry.MaxDecoded)).Decode(&header); err != nil {
		return err
	}
	if header.Fragment == nil || header.At.Before(s.now().Add(-30*time.Second)) {
		return nil
	}
	s.state.Pending = &pendingMeasurement{First: p.seq - uint64(header.Fragment.Index), Last: p.seq, At: header.At}
	return s.save()
}

func (s *Spool) nextSegment(stream string, fresh bool, part uint64) (segment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return segment{}, s.fault
	}
	if stream == "logs" && !s.state.Until.After(s.now()) {
		return segment{}, nil
	}
	for len(s.queues[stream]) > 0 {
		q := s.queues[stream]
		i := 0
		if part != 0 {
			var ok bool
			i, ok = slices.BinarySearchFunc(q, part, func(p segment, seq uint64) int { return cmp.Compare(p.seq, seq) })
			if !ok {
				return segment{}, nil
			}
		} else if fresh {
			i = len(q) - 1
			if stream == "metrics" {
				i = s.freshMetricIndex(q)
			}
		}
		p := q[i]
		p.resuming = fresh && part == 0 && i < len(q)-1
		if fresh && stream == "metrics" && i > 0 {
			group, _, split := strings.Cut(p.id, "-")
			if split && strings.HasPrefix(q[i-1].id, group+"-") {
				p.nextPart = q[i-1].seq
			}
		}
		data, err := os.ReadFile(s.path(p.name))
		if err != nil {
			return segment{}, err
		}
		p.data = data
		if p.filename(s.state) == p.name {
			if part == 0 && !p.resuming && p.nextPart != 0 {
				if err := s.beginMeasurement(p); err != nil {
					return segment{}, err
				}
			}
			return p, nil
		}
		if err := s.lose(p.seq); err != nil {
			return segment{}, err
		}
	}
	return segment{}, nil
}

func (s *Spool) Ack(stream, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ack(segment{stream: stream, id: id}, false)
}

func (s *Spool) ack(p segment, permanent bool) error {
	if s.fault != nil {
		return s.fault
	}
	for i, entry := range s.queues[p.stream] {
		if entry.id != p.id || p.seq != 0 && entry.seq != p.seq {
			continue
		}
		if permanent {
			if m := s.state.Pending; m != nil && entry.seq >= m.First && entry.seq <= m.Last {
				s.state.Pending = nil
			}
			s.state.Permanent++
			return s.lose(entry.seq)
		}
		if err := s.remove(p.stream, i); err != nil {
			return err
		}
		return s.dir.Sync()
	}
	return nil
}

func (s *Spool) lose(seq uint64) error {
	s.state.LostSeq = seq
	s.state.Losses++
	return s.saveAndPurge()
}

func (s *Spool) saveAndPurge() error {
	if err := s.save(); err != nil {
		return err
	}
	s.fault = s.purge()
	return s.fault
}

func (s *Spool) purge() error {
	for stream := range s.queues {
		through := s.state.EvictedThrough
		if stream == "logs" {
			through = max(through, s.state.Discard)
		}
		for len(s.queues[stream]) > 0 && s.queues[stream][0].seq <= through {
			if err := s.remove(stream, 0); err != nil {
				return err
			}
		}
		if seq := s.state.LostSeq; seq != 0 {
			i, ok := slices.BinarySearchFunc(s.queues[stream], seq, func(p segment, seq uint64) int { return cmp.Compare(p.seq, seq) })
			if ok {
				if err := s.remove(stream, i); err != nil {
					return err
				}
			}
		}
	}
	if err := s.dir.Sync(); err != nil {
		return err
	}
	s.state.EvictedThrough, s.state.Discard, s.state.LostSeq = 0, 0, 0
	return nil
}

func (s *Spool) deny(discard bool) error {
	if s.cancelLogs != nil {
		s.cancelLogs()
		s.logs, s.cancelLogs = nil, nil
	}
	s.state.Lease = 0
	s.state.Until = time.Time{}
	s.state.ServerUntil = time.Time{}
	s.state.AuthorizedAt = time.Time{}
	s.state.Cursors = nil
	s.state.Fence = s.state.Seq
	if discard && len(s.queues["logs"]) > 0 {
		s.state.Discard = s.state.Seq
		s.state.Losses += uint64(len(s.queues["logs"]))
		return s.saveAndPurge()
	}
	return s.save()
}

func (s *Spool) withdraw() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deny(true)
}

func (s *Spool) policy(local bool) spoolState {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !local && (!s.state.Until.IsZero() || len(s.queues["logs"]) > 0 || s.state.Seq > s.state.Fence) {
		_ = s.deny(true)
	} else if !s.state.Until.IsZero() && (!s.state.Until.After(now) || s.state.Until.After(now.Add(24*time.Hour))) {
		_ = s.deny(false)
	}
	if s.fault != nil {
		return spoolState{}
	}
	st := s.state
	st.Cursors = maps.Clone(st.Cursors)
	return st
}

func (s *Spool) logContext(parent context.Context, st spoolState) (context.Context, context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logs == nil {
		s.logs, s.cancelLogs = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithTimeout(s.logs, st.Until.Sub(s.now()))
	if parent.Err() != nil || s.fault != nil || st.Lease == 0 || s.state.Lease != st.Lease {
		cancel()
	}
	stop := context.AfterFunc(parent, cancel)
	return ctx, func() { stop(); cancel() }
}

func (s *Spool) confirm(p segment, a telemetry.Ack, local bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.id != a.ID {
		return errors.New("unmatched ACK")
	}
	now := s.now().UTC()
	if !s.state.Until.IsZero() && !s.state.Until.After(now) {
		if err := s.deny(false); err != nil {
			return err
		}
	}
	until := a.PolicyUntil
	if limit := now.Add(24 * time.Hour); until.After(limit) {
		until = limit
	}
	newer := p.seq > s.state.Fence && a.PolicyUntil.After(s.state.ServerUntil) && until.After(s.state.Until)
	switch {
	case !local || !a.LogsAllowed && (until.After(now) || p.seq > s.state.Fence):
		if err := s.deny(true); err != nil {
			return err
		}
	case a.LogsAllowed && newer && until.After(now) && (p.stream == "metrics" || !s.state.Until.IsZero()):
		if s.state.Until.IsZero() {
			s.state.AuthorizedAt = now
			s.state.Lease = p.seq
		}
		s.state.Until = until
		s.state.ServerUntil = a.PolicyUntil
		s.state.Fence = p.seq
		if err := s.save(); err != nil {
			return err
		}
	}
	return s.ack(p, false)
}

func (s *Spool) commitLogs(read spoolState, b telemetry.Batch, next map[string]LogCursor) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !read.Until.After(now) || !s.state.Until.After(now) || read.Lease == 0 || read.Lease != s.state.Lease {
		return nil
	}
	if len(b.Logs) > 0 {
		if err := s.put(b); err != nil {
			return err
		}
	}
	s.state.Cursors = next
	return s.save()
}

func (s *Spool) checkpoint(since time.Time, recent []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Since = since
	s.state.Recent = recent
	return s.save()
}

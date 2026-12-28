package ci

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/cooperspencer/frg/internal/store"
)

// DefaultMaxLogBytes caps a single job's persisted log file.
const DefaultMaxLogBytes int64 = 16 << 20

const logTruncatedNotice = "\n[frg] log truncated at size limit\n"

// LogStore persists job logs as plain files and tells those who follow one that
// it has grown. They read the file themselves (see forge.FollowLog).
type LogStore struct {
	dir      string
	MaxBytes int64 // maximum bytes persisted per job (0 = unlimited)
	fileMu   [64]sync.Mutex
	mu       sync.Mutex
	watches  map[int64]map[*LogWatch]struct{}
}

func (l *LogStore) jobLock(jobID int64) *sync.Mutex {
	return &l.fileMu[uint64(jobID)%uint64(len(l.fileMu))]
}

func NewLogStore(dir string) (*LogStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &LogStore{dir: dir, MaxBytes: DefaultMaxLogBytes, watches: map[int64]map[*LogWatch]struct{}{}}, nil
}

func (l *LogStore) path(jobID int64) string {
	return filepath.Join(l.dir, fmt.Sprintf("%d.log", jobID))
}

func (l *LogStore) Append(jobID int64, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	fmu := l.jobLock(jobID)
	fmu.Lock()
	f, err := os.OpenFile(l.path(jobID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmu.Unlock()
		return err
	}
	if l.MaxBytes > 0 {
		if st, serr := f.Stat(); serr == nil {
			cur := st.Size()
			if cur >= l.MaxBytes {
				f.Close()
				fmu.Unlock()
				return nil
			}
			if cur+int64(len(b)) > l.MaxBytes {
				rem := l.MaxBytes - cur
				b = append(append([]byte(nil), b[:rem]...), logTruncatedNotice...)
			}
		}
	}
	_, err = f.Write(b)
	f.Close()
	fmu.Unlock()

	l.mu.Lock()
	for w := range l.watches[jobID] {
		signal(w.grown)
	}
	l.mu.Unlock()
	return err
}

// Reset deletes a log.
func (l *LogStore) Reset(jobID int64) {
	fmu := l.jobLock(jobID)
	fmu.Lock()
	os.Remove(l.path(jobID))
	fmu.Unlock()

	l.mu.Lock()
	for w := range l.watches[jobID] {
		w.removed.Store(true) // before a new file can appear
		signal(w.changed)
	}
	l.mu.Unlock()
}

func (l *LogStore) Read(jobID int64) ([]byte, error) {
	b, err := os.ReadFile(l.path(jobID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	return b, err
}

// ReadTail reads at most the last maxBytes of jobID's log file without loading
// earlier bytes into memory. truncated is true when the file is larger than
// maxBytes.
func (l *LogStore) ReadTail(jobID int64, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 {
		b, err := l.Read(jobID)
		return b, false, err
	}
	f, err := os.Open(l.path(jobID))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	size := fi.Size()
	if size == 0 {
		return nil, false, nil
	}
	off := int64(0)
	truncated := false
	if size > maxBytes {
		off = size - maxBytes
		size = maxBytes
		truncated = true
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return nil, false, err
	}
	return buf[:n], truncated, nil
}

// ReadAt reads a log from off on. Like any io.ReaderAt it returns io.EOF when
// there is no more, also if the job hasn't written anything yet.
func (l *LogStore) ReadAt(jobID int64, p []byte, off int64) (int, error) {
	f, err := os.Open(l.path(jobID))
	if os.IsNotExist(err) {
		return 0, io.EOF
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return f.ReadAt(p, off)
}

// Size is the number of bytes a job has written.
func (l *LogStore) Size(jobID int64) int64 {
	fi, err := os.Stat(l.path(jobID))
	if err != nil {
		return 0
	}
	return fi.Size()
}

// LogWatch tells when a job's log or status has changed. It carries no data:
// signals that nobody has received yet are merged, so none gets lost, however
// slow the receiver is.
type LogWatch struct {
	Grown   <-chan struct{} // there is more output
	Changed <-chan struct{} // the job may have another status

	grown, changed chan struct{}
	removed        atomic.Bool
	stop           func()
}

// Removed: the log was deleted. What is in the file since then, if anything,
// belongs to another attempt.
func (w *LogWatch) Removed() bool { return w.removed.Load() }

func (w *LogWatch) Stop() { w.stop() }

func (l *LogStore) Watch(jobID int64) *LogWatch {
	w := &LogWatch{grown: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	w.Grown, w.Changed = w.grown, w.changed
	w.stop = func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.watches[jobID], w)
		if len(l.watches[jobID]) == 0 {
			delete(l.watches, jobID)
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.watches[jobID] == nil {
		l.watches[jobID] = map[*LogWatch]struct{}{}
	}
	l.watches[jobID][w] = struct{}{}
	return w
}

// StatusChanged wakes those who follow the logs of jobs.
func (l *LogStore) StatusChanged(jobs []*store.Job) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, j := range jobs {
		for w := range l.watches[j.ID] {
			signal(w.changed)
		}
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default: // the last signal is still waiting
	}
}

// Broker is a tiny pub/sub for "something changed" notifications so UIs can
// refresh without polling the database. A message goes only to those who
// subscribed to its topic, and to those who subscribed to all of them.
type Broker struct {
	mu     sync.Mutex
	all    map[chan string]struct{}
	topics map[string]map[chan string]struct{}
}

func NewBroker() *Broker {
	return &Broker{all: map[chan string]struct{}{}, topics: map[string]map[chan string]struct{}{}}
}

func (b *Broker) Publish(topic string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.topics[topic] {
		sendTopic(ch, topic)
	}
	for ch := range b.all {
		sendTopic(ch, topic)
	}
}

func sendTopic(ch chan string, topic string) {
	select {
	case ch <- topic:
	default: // the subscriber is behind: it refreshes anyway
	}
}

// Subscribe receives messages for topics, or for all topics if none is given.
// Call the returned function to stop; calling it more than once is safe.
func (b *Broker) Subscribe(topics ...string) (<-chan string, func()) {
	ch := make(chan string, 64)
	b.mu.Lock()
	if len(topics) == 0 {
		b.all[ch] = struct{}{}
	}
	for _, t := range topics {
		if b.topics[t] == nil {
			b.topics[t] = map[chan string]struct{}{}
		}
		b.topics[t][ch] = struct{}{}
	}
	b.mu.Unlock()
	return ch, sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.all, ch)
		for _, t := range topics {
			delete(b.topics[t], ch)
			if len(b.topics[t]) == 0 {
				delete(b.topics, t)
			}
		}
		close(ch)
	})
}

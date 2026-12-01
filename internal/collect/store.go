// Package collect records live market data and news to a local dataset for research:
// 1-second order-book/trade snapshots, multi-feed headlines, and historical backfills
// (Coinbase 1-minute candles, GDELT headlines). Rows are JSON lines in daily gzip files;
// each flush appends a new gzip member, which standard gzip readers read as one stream.
package collect

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// dailyStore buffers JSON rows and appends them to <dir>/<YYYY-MM-DD>.jsonl.gz (UTC days).
type dailyStore struct {
	dir     string
	mu      sync.Mutex
	buf     map[string][]byte // day -> pending lines
	total   uint64
	dropped uint64 // rows discarded after repeated flush failures

	flushMu sync.Mutex      // one flush at a time, so the tail check never sees our own append half-written
	checked map[string]bool // day files whose tail was checked since start
}

// maxPendingBytes bounds the unflushed bytes kept per day when writes keep failing.
const maxPendingBytes = 64 << 20

func newDailyStore(dir string) (*dailyStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &dailyStore{dir: dir, buf: map[string][]byte{}, checked: map[string]bool{}}, nil
}

// Add buffers one row stamped at t.
func (s *dailyStore) Add(t time.Time, row any) error {
	b, err := json.Marshal(row)
	if err != nil {
		return err
	}
	day := t.UTC().Format("2006-01-02")
	s.mu.Lock()
	s.buf[day] = append(append(s.buf[day], b...), '\n')
	s.total++
	s.mu.Unlock()
	return nil
}

// Flush appends all buffered rows to their day files as new gzip members.
func (s *dailyStore) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	pending := s.buf
	s.buf = map[string][]byte{}
	s.mu.Unlock()
	var firstErr error
	for day, data := range pending {
		path := filepath.Join(s.dir, day+".jsonl.gz")
		var err error
		if !s.checked[day] {
			err = cutTornTail(path)
			s.checked[day] = err == nil
		}
		if err == nil {
			err = appendGzip(path, data)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if err != nil {
			s.mu.Lock() // keep the data for the next flush attempt, bounded so a dead disk cannot exhaust RAM
			if kept := append(data, s.buf[day]...); len(kept) <= maxPendingBytes {
				s.buf[day] = kept
			} else {
				s.dropped += uint64(bytes.Count(data, []byte{'\n'})) // newer rows already in s.buf are kept
			}
			s.mu.Unlock()
		}
	}
	return firstErr
}

// Dropped returns rows discarded because a day's pending buffer exceeded its cap.
func (s *dailyStore) Dropped() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Total returns the number of rows accepted since start.
func (s *dailyStore) Total() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

var (
	gzipBufPool = sync.Pool{
		New: func() any {
			b := new(bytes.Buffer)
			b.Grow(16 << 10)
			return b
		},
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestCompression)
			return zw
		},
	}
)

// cutTornTail moves the bytes after the last whole gzip member (a power cut mid-append) into a .torn-<ns> file beside
// path. Rows appended behind such bytes could not be read back. Damage between whole members is left as it is.
func cutTornTail(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	end, pos := 0, 0 // end of the last whole member, start of the next candidate
	for pos < len(data) {
		br := bytes.NewReader(data[pos:])
		zr, err := gzip.NewReader(br)
		if err == nil {
			zr.Multistream(false)
			_, err = io.Copy(io.Discard, zr)
		}
		if err == nil {
			pos = len(data) - br.Len()
			end = pos
			continue
		}
		next := bytes.Index(data[pos+1:], []byte{0x1f, 0x8b, 0x08})
		if next < 0 {
			break
		}
		pos += 1 + next
	}
	if end == len(data) {
		return nil
	}
	// Keep the bytes on disk before shortening the file; a torn member can still hold readable rows.
	torn, err := os.OpenFile(fmt.Sprintf("%s.torn-%d", path, time.Now().UnixNano()), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err = torn.Write(data[end:]); err == nil {
		err = torn.Sync()
	}
	if cerr := torn.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if fi, err := os.Stat(path); err != nil || fi.Size() != int64(len(data)) {
		return fmt.Errorf("%s changed during the tail check (err %v)", path, err)
	}
	log.Printf("collect: %s: moved %d torn bytes to %s", path, len(data)-end, torn.Name())
	return os.Truncate(path, int64(end))
}

func appendGzip(path string, data []byte) error {
	// Compress in memory first so the file sees a single write: a failure then
	// cannot leave a half-written member in the middle of the file, and any
	// partial write is rolled back by truncating to the original size.
	mem := gzipBufPool.Get().(*bytes.Buffer)
	mem.Reset()
	defer func() {
		if mem.Cap() <= 4<<20 {
			mem.Reset()
			gzipBufPool.Put(mem)
		}
	}()

	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(mem)
	// Keep BestCompression member output while reusing the deflate state across flushes.
	if _, err := zw.Write(data); err != nil {
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
		return err
	}
	if err := zw.Close(); err != nil {
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
		return err
	}
	zw.Reset(io.Discard)
	gzipWriterPool.Put(zw)

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	var before int64 = -1
	if fi, err := f.Stat(); err == nil {
		before = fi.Size()
	}
	if _, err := f.Write(mem.Bytes()); err != nil {
		if before >= 0 {
			_ = f.Truncate(before)
		}
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ReadRows decodes every JSON line of a (multi-member) .jsonl.gz file into fn.
// A truncated final member (crash mid-write) ends reading without an error.
func ReadRows(path string, fn func(line []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		return err
	}
	defer zr.Close()
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && err != io.ErrUnexpectedEOF {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// recentDayFiles lists up to n most recent day files in dir.
func recentDayFiles(dir string, n int) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl.gz"))
	sort.Strings(matches)
	if len(matches) > n {
		matches = matches[len(matches)-n:]
	}
	return matches
}

func dayFileExists(dir string, day time.Time) bool {
	_, err := os.Stat(filepath.Join(dir, day.UTC().Format("2006-01-02")+".jsonl.gz"))
	return err == nil
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' || r == ':' {
			return '_'
		}
		return r
	}, s)
}

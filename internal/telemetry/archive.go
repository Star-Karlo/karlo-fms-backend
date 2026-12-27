package telemetry

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// A shared read goes on without its caller, so it needs its own end.
	archiveRead = 2 * time.Minute

	keptBytes     = 32 << 20
	keptEachBytes = 4 << 20
	keptFor       = 24 * time.Hour
	// A tracker can send points late, so a period is kept only some time after its end.
	keptAfterEnd = 24 * time.Hour
)

// HotStart is the oldest time telemetry's hot tier holds, as its coldBoundary.
func HotStart(now time.Time, hotDays int) time.Time {
	return now.UTC().AddDate(0, 0, -hotDays).Truncate(24 * time.Hour)
}

// archive shares the reads of archived GPS points and keeps the last answers.
type archive struct {
	hotDays int
	read    time.Duration
	flight  singleflight.Group
	kept    keptPoints
}

func newArchive() *archive {
	return &archive{hotDays: 7, read: archiveRead, kept: keptPoints{max: keptBytes, maxEach: keptEachBytes}}
}

// WithHotDays sets how many days the hot tier holds. It must equal telemetry's
// RETENTION_DAYS.
func (c *Client) WithHotDays(days int) *Client {
	c.archive.hotDays = days
	return c
}

// Archived reports whether a window that starts at from reads the archive.
func (c *Client) Archived(from time.Time) bool {
	return from.Before(HotStart(time.Now(), c.archive.hotDays))
}

// HistoryShared returns every GPS point of an archived window. Callers of the
// same window share one read, which goes on when they leave, and the points of a
// window that ended a day ago are kept for a day after their last use. The caller must not change the
// points, and must have checked that the tracker is the company's.
func (c *Client) HistoryShared(ctx context.Context, imei string, from, to time.Time, fields []string) ([]Position, error) {
	from, to = from.UTC().Truncate(time.Second), to.UTC().Truncate(time.Second)
	key := fmt.Sprintf("%s %d %d %v", imei, from.Unix(), to.Unix(), fields)
	done := c.archive.flight.DoChan(key, func() (any, error) {
		return c.readArchive(key, imei, from, to, fields)
	})
	select {
	case r := <-done:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]Position), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) readArchive(key, imei string, from, to time.Time, fields []string) ([]Position, error) {
	a := c.archive
	if packed := a.kept.get(key, time.Now()); packed != nil {
		points, err := unpackPoints(packed)
		if err == nil {
			return points, nil
		}
		log.Printf("telemetry: kept points of %s: %v", imei, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.read)
	defer cancel()
	points, truncated, err := c.historyWindow(ctx, imei, from, to, fields, 0)
	if err != nil {
		return nil, err
	}
	if now := time.Now(); !truncated && !to.After(now.Add(-keptAfterEnd)) {
		packed, err := packPoints(points)
		if err != nil {
			log.Printf("telemetry: points of %s are not kept: %v", imei, err)
			return points, nil
		}
		a.kept.put(key, packed, now)
	}
	return points, nil
}

func packPoints(points []Position) ([]byte, error) {
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	enc := json.NewEncoder(zw)
	for i := range points {
		if err := enc.Encode(&points[i]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return bytes.Clone(out.Bytes()), nil
}

func unpackPoints(packed []byte) ([]Position, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(zr)
	points := []Position{}
	for {
		var p Position
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return points, nil
		} else if err != nil {
			return nil, err
		}
		points = append(points, p)
	}
}

// keptPoints holds packed answers in memory, up to max bytes. The one used
// longest ago goes first.
type keptPoints struct {
	max, maxEach int

	mu    sync.Mutex
	size  int
	order list.List // of *keptAnswer, the last used in front
	byKey map[string]*list.Element
}

type keptAnswer struct {
	key    string
	packed []byte
	used   time.Time
}

func (k *keptPoints) get(key string, now time.Time) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	e := k.byKey[key]
	if e == nil {
		return nil
	}
	a := e.Value.(*keptAnswer)
	if now.Sub(a.used) >= keptFor {
		k.drop(e)
		return nil
	}
	a.used = now
	k.order.MoveToFront(e)
	return a.packed
}

func (k *keptPoints) put(key string, packed []byte, now time.Time) {
	if len(packed) > k.maxEach {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if e := k.byKey[key]; e != nil {
		k.drop(e)
	}
	if k.byKey == nil {
		k.byKey = map[string]*list.Element{}
	}
	k.byKey[key] = k.order.PushFront(&keptAnswer{key, packed, now})
	k.size += len(packed)
	for k.size > k.max {
		k.drop(k.order.Back())
	}
}

func (k *keptPoints) drop(e *list.Element) {
	a := k.order.Remove(e).(*keptAnswer)
	delete(k.byKey, a.key)
	k.size -= len(a.packed)
}

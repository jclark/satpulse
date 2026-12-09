package lab

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	tempSampleInterval = time.Second
	tempStaleAge       = 15 * time.Second
)

type tempSampler struct {
	mu      sync.RWMutex
	entries []*tempEntry
	byName  map[string]*tempEntry
}

type tempEntry struct {
	name      string
	path      string
	reader    tempReader
	hasVal    bool
	celsius   float64
	updatedAt time.Time
	errCount  int
	lastError string
}

type tempReader interface {
	readCelsius() (float64, error)
}

func newTempSampler(cfgs []TempConfig) (*tempSampler, error) {
	ts := &tempSampler{
		entries: make([]*tempEntry, len(cfgs)),
		byName:  make(map[string]*tempEntry, len(cfgs)),
	}
	now := time.Now().UTC()
	for i, c := range cfgs {
		r, err := resolveTempReader(c.Path)
		if err != nil {
			return nil, fmt.Errorf("temp %q: %w", c.Name, err)
		}
		v, err := r.readCelsius()
		if err != nil {
			return nil, fmt.Errorf("temp %q: initial read failed: %w", c.Name, err)
		}
		e := &tempEntry{
			name:      c.Name,
			path:      c.Path,
			reader:    r,
			hasVal:    true,
			celsius:   v,
			updatedAt: now,
		}
		ts.entries[i] = e
		ts.byName[c.Name] = e
	}
	return ts, nil
}

func (ts *tempSampler) start(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup, onWarning func(string)) {
	if len(ts.entries) == 0 {
		return
	}
	wg.Go(func() {
		ticker := time.NewTicker(tempSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				ts.sampleAll(lg, onWarning)
			}
		}
	})
}

func (ts *tempSampler) sampleAll(lg *slog.Logger, onWarning func(string)) {
	now := time.Now().UTC()
	for _, e := range ts.entries {
		v, err := e.reader.readCelsius()
		ts.mu.Lock()
		if err != nil {
			e.errCount++
			e.lastError = err.Error()
			count := e.errCount
			ts.mu.Unlock()
			if count == 1 {
				msg := fmt.Sprintf("temperature read failed for %s: %v", e.name, err)
				lg.Warn(msg, "temp", e.name, "path", e.path)
				if onWarning != nil {
					onWarning(msg)
				}
			} else if count == 2 {
				lg.Warn("continuing to fail reading temperature", "temp", e.name, "path", e.path, "err", err)
			}
			continue
		}
		prevErrs := e.errCount
		e.hasVal = true
		e.celsius = v
		e.updatedAt = now
		e.errCount = 0
		e.lastError = ""
		ts.mu.Unlock()
		if prevErrs >= 2 {
			lg.Info("resumed reading temperature", "temp", e.name, "celsius", v)
		}
	}
}

// reading returns the latest temperature in degrees Celsius of the named
// source, or nil when name is empty or no fresh reading is available.
func (ts *tempSampler) reading(name string, now time.Time) *float64 {
	if ts == nil || name == "" {
		return nil
	}
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	e, ok := ts.byName[name]
	if !ok || !e.hasVal || now.Sub(e.updatedAt) > tempStaleAge {
		return nil
	}
	v := e.celsius
	return &v
}

func (ts *tempSampler) snapshots() []TempStatus {
	if ts == nil || len(ts.entries) == 0 {
		return nil
	}
	now := time.Now().UTC()
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	out := make([]TempStatus, len(ts.entries))
	for i, e := range ts.entries {
		st := TempStatus{
			Name:  e.name,
			Path:  e.path,
			Error: e.lastError,
		}
		if e.hasVal {
			v := e.celsius
			t := e.updatedAt
			st.Celsius = &v
			st.UpdatedAt = &t
			st.Stale = now.Sub(e.updatedAt) > tempStaleAge
		}
		out[i] = st
	}
	return out
}

// resolveTempReader inspects path and builds a reader for either a direct sysfs
// temperature file (in millidegrees Celsius) or an IIO/hwmon/thermal directory.
func resolveTempReader(path string) (tempReader, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return milliFileTemp{path: path}, nil
	}
	if p := filepath.Join(path, "in_temp_input"); fileExists(p) {
		return milliFileTemp{path: p}, nil
	}
	rawPath := filepath.Join(path, "in_temp_raw")
	scalePath := filepath.Join(path, "in_temp_scale")
	if fileExists(rawPath) && fileExists(scalePath) {
		scale, err := readFloatFileRetryEIO(scalePath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", scalePath, err)
		}
		var offset float64
		if offPath := filepath.Join(path, "in_temp_offset"); fileExists(offPath) {
			offset, err = readFloatFileRetryEIO(offPath)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", offPath, err)
			}
		}
		return iioRawTemp{rawPath: rawPath, scale: scale, offset: offset}, nil
	}
	if p := filepath.Join(path, "temp1_input"); fileExists(p) {
		return milliFileTemp{path: p}, nil
	}
	if p := filepath.Join(path, "temp"); fileExists(p) {
		return milliFileTemp{path: p}, nil
	}
	return nil, fmt.Errorf("%s: no recognized temperature file (expected in_temp_input, in_temp_raw+in_temp_scale, temp1_input, or temp)", path)
}

type milliFileTemp struct {
	path string
}

func (r milliFileTemp) readCelsius() (float64, error) {
	v, err := readFloatFileRetryEIO(r.path)
	if err != nil {
		return 0, err
	}
	return v / 1000.0, nil
}

type iioRawTemp struct {
	rawPath string
	scale   float64
	offset  float64
}

func (r iioRawTemp) readCelsius() (float64, error) {
	raw, err := readFloatFileRetryEIO(r.rawPath)
	if err != nil {
		return 0, err
	}
	return (raw + r.offset) * r.scale / 1000.0, nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func readFloatFileRetryEIO(path string) (float64, error) {
	data, err := os.ReadFile(path)
	if err != nil && errors.Is(err, syscall.EIO) {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(data))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s (%q): %w", path, s, err)
	}
	return v, nil
}

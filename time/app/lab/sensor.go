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
	sensorSampleInterval = time.Second
	sensorStaleAge       = 15 * time.Second
)

// measureTemp names the temperature reading, in sensor records and in the metadata.
const measureTemp = "temp"

// sensorSampler reads every sensor periodically and gives each reading as a record.
type sensorSampler struct {
	mu      sync.RWMutex
	entries []*sensorEntry
}

type sensorEntry struct {
	name      string
	path      string
	device    string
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

func newSensorSampler(cfgs []SensorConfig) (*sensorSampler, error) {
	ss := &sensorSampler{entries: make([]*sensorEntry, len(cfgs))}
	now := time.Now().UTC()
	for i, c := range cfgs {
		r, err := resolveTempReader(c.Path)
		if err != nil {
			return nil, fmt.Errorf("sensor %q: %w", c.Name, err)
		}
		v, err := r.readCelsius()
		if err != nil {
			return nil, fmt.Errorf("sensor %q: initial read failed: %w", c.Name, err)
		}
		ss.entries[i] = &sensorEntry{
			name:      c.Name,
			path:      c.Path,
			device:    sensorDevice(c.Path),
			reader:    r,
			hasVal:    true,
			celsius:   v,
			updatedAt: now,
		}
	}
	return ss, nil
}

// start launches the sampling goroutine and returns the channel of its records,
// which is nil when there are no sensors.
func (ss *sensorSampler) start(ctx context.Context, lg *slog.Logger, wg *sync.WaitGroup, onWarning func(string)) <-chan SensorRecord {
	if len(ss.entries) == 0 {
		return nil
	}
	ch := make(chan SensorRecord, len(ss.entries))
	wg.Go(func() {
		ticker := time.NewTicker(sensorSampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			for _, rec := range ss.sampleAll(lg, onWarning) {
				select {
				case ch <- rec:
				case <-ctx.Done():
					return
				}
			}
		}
	})
	return ch
}

// sampleAll reads every sensor once and returns a record for each that could be read.
func (ss *sensorSampler) sampleAll(lg *slog.Logger, onWarning func(string)) []SensorRecord {
	var recs []SensorRecord
	for _, e := range ss.entries {
		v, err := e.reader.readCelsius()
		tRead := time.Now().UTC()
		ss.mu.Lock()
		if err != nil {
			e.errCount++
			e.lastError = err.Error()
			count := e.errCount
			ss.mu.Unlock()
			if count == 1 {
				msg := fmt.Sprintf("sensor %s: read failed: %v", e.name, err)
				lg.Warn(msg, "sensor", e.name, "path", e.path)
				if onWarning != nil {
					onWarning(msg)
				}
			} else if count == 2 {
				lg.Warn("continuing to fail reading sensor", "sensor", e.name, "path", e.path, "err", err)
			}
			continue
		}
		prevErrs := e.errCount
		e.hasVal = true
		e.celsius = v
		e.updatedAt = tRead
		e.errCount = 0
		e.lastError = ""
		ss.mu.Unlock()
		if prevErrs >= 2 {
			lg.Info("resumed reading sensor", "sensor", e.name, "celsius", v)
		}
		recs = append(recs, SensorRecord{Sensor: e.name, Temp: v, TRead: tRead})
	}
	return recs
}

func (ss *sensorSampler) metadata() []SensorMetadata {
	if len(ss.entries) == 0 {
		return nil
	}
	md := make([]SensorMetadata, len(ss.entries))
	for i, e := range ss.entries {
		md[i] = SensorMetadata{Name: e.name, Path: e.path, Device: e.device, Measure: []string{measureTemp}}
	}
	return md
}

func (ss *sensorSampler) snapshots() []SensorStatus {
	if ss == nil || len(ss.entries) == 0 {
		return nil
	}
	now := time.Now().UTC()
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	out := make([]SensorStatus, len(ss.entries))
	for i, e := range ss.entries {
		st := SensorStatus{
			Name:   e.name,
			Path:   e.path,
			Device: e.device,
			Error:  e.lastError,
		}
		if e.hasVal {
			v := e.celsius
			t := e.updatedAt
			st.Celsius = &v
			st.UpdatedAt = &t
			st.Stale = now.Sub(e.updatedAt) > sensorStaleAge
		}
		out[i] = st
	}
	return out
}

// sensorDevice returns the kernel's name for the device that path belongs to,
// or "" when it gives none: the name file of an IIO or hwmon device, or the
// type file of a thermal zone. path is the device's directory or a file in it.
func sensorDevice(path string) string {
	dir := path
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		dir = filepath.Dir(path)
	}
	for _, f := range []string{"name", "type"} {
		if data, err := os.ReadFile(filepath.Join(dir, f)); err == nil {
			if s := strings.TrimSpace(string(data)); s != "" {
				return s
			}
		}
	}
	return ""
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

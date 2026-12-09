package lab

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestTempReaders(t *testing.T) {
	dir := t.TempDir()

	// 1. Direct sysfs file (millidegrees C)
	directPath := filepath.Join(dir, "temp1_input")
	if err := os.WriteFile(directPath, []byte("27125\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := resolveTempReader(directPath)
	if err != nil {
		t.Fatalf("direct: %v", err)
	}
	if v, err := r.readCelsius(); err != nil || v != 27.125 {
		t.Errorf("direct = %v, %v; want 27.125", v, err)
	}

	// 2. IIO directory with in_temp_input
	iioInputDir := filepath.Join(dir, "iio_input")
	os.MkdirAll(iioInputDir, 0o755)
	os.WriteFile(filepath.Join(iioInputDir, "in_temp_input"), []byte("31500\n"), 0o644)
	r, err = resolveTempReader(iioInputDir)
	if err != nil {
		t.Fatalf("iio input: %v", err)
	}
	if v, err := r.readCelsius(); err != nil || v != 31.5 {
		t.Errorf("iio input = %v, %v; want 31.5", v, err)
	}

	// 3. IIO directory with in_temp_raw + in_temp_scale (e.g. TMP117)
	iioRawDir := filepath.Join(dir, "iio_raw")
	os.MkdirAll(iioRawDir, 0o755)
	os.WriteFile(filepath.Join(iioRawDir, "in_temp_raw"), []byte("3200\n"), 0o644)
	os.WriteFile(filepath.Join(iioRawDir, "in_temp_scale"), []byte("7.8125\n"), 0o644)
	r, err = resolveTempReader(iioRawDir)
	if err != nil {
		t.Fatalf("iio raw: %v", err)
	}
	if v, err := r.readCelsius(); err != nil || math.Abs(v-25.0) > 1e-9 {
		t.Errorf("iio raw = %v, %v; want 25.0", v, err)
	}

	// 4. IIO directory with raw + scale + offset
	iioOffDir := filepath.Join(dir, "iio_off")
	os.MkdirAll(iioOffDir, 0o755)
	os.WriteFile(filepath.Join(iioOffDir, "in_temp_raw"), []byte("100\n"), 0o644)
	os.WriteFile(filepath.Join(iioOffDir, "in_temp_offset"), []byte("250\n"), 0o644)
	os.WriteFile(filepath.Join(iioOffDir, "in_temp_scale"), []byte("100\n"), 0o644)
	r, err = resolveTempReader(iioOffDir)
	if err != nil {
		t.Fatalf("iio offset: %v", err)
	}
	if v, err := r.readCelsius(); err != nil || math.Abs(v-35.0) > 1e-9 {
		t.Errorf("iio offset = %v, %v; want 35.0", v, err)
	}

	// 5. hwmon directory
	hwmonDir := filepath.Join(dir, "hwmon0")
	os.MkdirAll(hwmonDir, 0o755)
	os.WriteFile(filepath.Join(hwmonDir, "temp1_input"), []byte("42000\n"), 0o644)
	r, err = resolveTempReader(hwmonDir)
	if err != nil {
		t.Fatalf("hwmon: %v", err)
	}
	if v, err := r.readCelsius(); err != nil || v != 42.0 {
		t.Errorf("hwmon = %v, %v; want 42.0", v, err)
	}

	// 6. Empty directory fails
	emptyDir := filepath.Join(dir, "empty")
	os.MkdirAll(emptyDir, 0o755)
	if _, err := resolveTempReader(emptyDir); err == nil {
		t.Error("expected error for empty directory")
	}
}

func TestTempSamplerReading(t *testing.T) {
	f := filepath.Join(t.TempDir(), "t1")
	if err := os.WriteFile(f, []byte("25000\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ts, err := newTempSampler([]TempConfig{{Name: "tcxo", Path: f}})
	if err != nil {
		t.Fatalf("newTempSampler: %v", err)
	}
	now := time.Now().UTC()
	v := 25.0
	tests := []struct {
		name   string
		source string
		now    time.Time
		expect *float64
	}{
		{name: "fresh", source: "tcxo", now: now, expect: &v},
		{name: "no source", source: "", now: now},
		{name: "stale", source: "tcxo", now: now.Add(tempStaleAge + time.Second)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ts.reading(tc.source, tc.now)
			if !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got  %v\nwant %v", got, tc.expect)
			}
		})
	}
}

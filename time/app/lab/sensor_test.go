package lab

import (
	"io"
	"log/slog"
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

func TestSensorSampler(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "iio:device0")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	for name, content := range map[string]string{"in_temp_input": "25000\n", "name": "tmp117\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	ss, err := newSensorSampler([]SensorConfig{{Name: "tcxo", Path: dir}})
	if err != nil {
		t.Fatalf("newSensorSampler: %v", err)
	}
	expectMeta := []SensorMetadata{{Name: "tcxo", Path: dir, Device: "tmp117", Measure: []string{"temp"}}}
	if got := ss.metadata(); !reflect.DeepEqual(got, expectMeta) {
		t.Errorf("got  %+v\nwant %+v", got, expectMeta)
	}
	lg := slog.New(slog.NewTextHandler(io.Discard, nil))
	recs := ss.sampleAll(lg, nil)
	for i := range recs {
		recs[i].TRead = time.Time{}
	}
	expect := []SensorRecord{{Sensor: "tcxo", Temp: 25}}
	if !reflect.DeepEqual(recs, expect) {
		t.Errorf("got  %+v\nwant %+v", recs, expect)
	}
	// A sensor that cannot be read gives no record.
	if err := os.Remove(filepath.Join(dir, "in_temp_input")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if recs := ss.sampleAll(lg, nil); len(recs) != 0 {
		t.Errorf("got %+v, want no records", recs)
	}
}

func TestSensorDevice(t *testing.T) {
	dir := t.TempDir()
	write := func(sub, name, content string) string {
		d := filepath.Join(dir, sub)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return p
	}
	write("iio", "name", "tmp117\n")
	hwmonInput := write("hwmon", "temp1_input", "30000\n")
	write("hwmon", "name", "amc6821\n")
	write("thermal", "type", "cpu-thermal\n")
	write("bare", "temp", "30000\n")
	tests := []struct {
		name   string
		path   string
		expect string
	}{
		{name: "IIO directory", path: filepath.Join(dir, "iio"), expect: "tmp117"},
		{name: "file in hwmon directory", path: hwmonInput, expect: "amc6821"},
		{name: "thermal zone", path: filepath.Join(dir, "thermal"), expect: "cpu-thermal"},
		{name: "no name", path: filepath.Join(dir, "bare"), expect: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sensorDevice(tc.path); got != tc.expect {
				t.Errorf("got %q, want %q", got, tc.expect)
			}
		})
	}
}

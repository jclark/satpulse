package lab

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jclark/satpulse/gps/gpsprot"
	"github.com/jclark/satpulse/gps/ptime"
)

// Record is the line of the JSONL stream for a pulse.
// It has no type field so clock-model tools can read it directly.
type Record struct {
	Chan      string     `json:"chan"`
	Timestamp ptime.Time `json:"timestamp"`
	TRead     time.Time  `json:"tRead"`
	TPulse    *time.Time `json:"tPulse,omitempty"`
	QErr      *float64   `json:"qErr,omitempty"`
}

// SensorRecord is the line of the JSONL stream for a reading of a sensor.
// It is told apart from a pulse record by its fields.
type SensorRecord struct {
	Sensor string    `json:"sensor"`
	Temp   float64   `json:"temp"` // degrees Celsius
	TRead  time.Time `json:"tRead"`
}

// Metadata holds the constant metadata for a run.
type Metadata struct {
	Version   string           `json:"version"`
	StartTime time.Time        `json:"startTime"`
	Instance  string           `json:"instance"`
	Run       int              `json:"run"`
	PHC       PHCMetadata      `json:"phc"`
	Channels  []ChanMetadata   `json:"channels"`
	Sensors   []SensorMetadata `json:"sensors,omitempty"`
}

// PHCMetadata describes the PHC used by a run.
type PHCMetadata struct {
	Device     string  `json:"device"`
	Interface  string  `json:"interface,omitempty"`
	Driver     string  `json:"driver,omitempty"`
	ExttsChans int     `json:"exttsChans"`
	Pins       int     `json:"pins,omitempty"`
	FreqOffset float64 `json:"freqOffset"`
	// Sensor names the preferred sensor for the PHC's clock.
	Sensor string `json:"sensor,omitempty"`
}

// ChanMetadata describes one configured channel in Metadata.
type ChanMetadata struct {
	Name     string  `json:"name"`
	PHCIndex uint32  `json:"phcIndex"`
	PHCPin   *uint32 `json:"phcPin,omitempty"`
	Edges    int     `json:"edges,omitempty"`
	// Oscillator marks a channel whose phase is arbitrary and whose frequency is what matters.
	Oscillator bool                  `json:"oscillator,omitempty"`
	Sensor     string                `json:"sensor,omitempty"` // the preferred sensor
	Serial     string                `json:"serial,omitempty"`
	TCP        string                `json:"tcp,omitempty"`
	Receiver   *gpsprot.ReceiverInfo `json:"receiver,omitempty"`
	Config     *gpsprot.ConfigProps  `json:"config,omitempty"`
}

// SensorMetadata describes one configured sensor in Metadata.
type SensorMetadata struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// Device is the kernel's name for the device, when it gives one.
	Device string `json:"device,omitempty"`
	// Measure lists the readings that the sensor's records carry.
	Measure []string `json:"measure"`
}

// runFiles owns the per-run record file and sidecar metadata JSON file. The
// record file is gzip-compressed JSONL, with a gzip member for each block.
type runFiles struct {
	run        int
	streamPath string
	metaPath   string
	streamFile *os.File
	streamSize int64
	metaFile   *os.File
}

const (
	streamExt = ".jsonl.gz"
	metaExt   = ".meta.json"
)

func openRunFiles(dir, instance string) (*runFiles, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	next, err := nextRunNumber(dir, instance)
	if err != nil {
		return nil, err
	}
	const maxAttempts = 1000
	for i := range maxAttempts {
		n := next + i
		streamPath := filepath.Join(dir, fmt.Sprintf("%s.%d%s", instance, n, streamExt))
		metaPath := filepath.Join(dir, fmt.Sprintf("%s.%d%s", instance, n, metaExt))
		// O_DSYNC makes the write of a block return only when the block is on
		// the disk, so that the file ends with a whole block after a power failure
		// unless the power fails during a write.
		sf, err := os.OpenFile(streamPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND|syscall.O_DSYNC, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, err
		}
		mf, err := os.OpenFile(metaPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			sf.Close()
			os.Remove(streamPath)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, err
		}
		if err := syncDir(dir); err != nil {
			sf.Close()
			mf.Close()
			return nil, err
		}
		return &runFiles{
			run:        n,
			streamPath: streamPath,
			metaPath:   metaPath,
			streamFile: sf,
			metaFile:   mf,
		}, nil
	}
	return nil, fmt.Errorf("could not allocate unique run files for %q in %s", instance, dir)
}

// syncDir makes the names of the files created in dir survive a power failure.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	return errors.Join(err, d.Close())
}

func nextRunNumber(dir, instance string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	prefix := instance + "."
	maxN := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := name[len(prefix):]
		var numStr string
		if strings.HasSuffix(rest, streamExt) {
			numStr = strings.TrimSuffix(rest, streamExt)
		} else if strings.HasSuffix(rest, metaExt) {
			numStr = strings.TrimSuffix(rest, metaExt)
		} else {
			continue
		}
		n, err := strconv.Atoi(numStr)
		if err == nil && n > maxN {
			maxN = n
		}
	}
	return maxN + 1, nil
}

func (rf *runFiles) writeMeta(meta *Metadata) error {
	if rf.metaFile == nil {
		return nil
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, writeErr := rf.metaFile.Write(data)
	if writeErr == nil {
		writeErr = rf.metaFile.Sync()
	}
	closeErr := rf.metaFile.Close()
	rf.metaFile = nil
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// writeBlock appends a block to the record file as a gzip member, in a single
// write. If the write fails part of the way, for example because the disk is
// full, the file is cut back, so that it stays a valid gzip file.
func (rf *runFiles) writeBlock(b *block) error {
	n, err := rf.streamFile.Write(b.member())
	if err != nil {
		if n > 0 {
			err = errors.Join(err, rf.streamFile.Truncate(rf.streamSize))
		}
		return err
	}
	rf.streamSize += int64(n)
	return nil
}

func (rf *runFiles) close() error {
	var err1, err2 error
	if rf.metaFile != nil {
		err1 = rf.metaFile.Close()
		rf.metaFile = nil
	}
	if rf.streamFile != nil {
		err2 = rf.streamFile.Close()
		rf.streamFile = nil
	}
	return errors.Join(err1, err2)
}

func marshalRecord(rec any) ([]byte, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

package lab

import (
	"sync"
	"time"

	"github.com/jclark/satpulse/gps/lib/ntptime"
	"github.com/jclark/satpulse/gps/ptime"
)

const maxStoredWarnings = 100

// WarningEntry records a runtime warning for display on the status page and /status endpoint.
type WarningEntry struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// NTPStatus summarizes the kernel NTP state of the system clock.
type NTPStatus struct {
	Synchronized bool      `json:"synchronized"`
	EstErrorNs   int64     `json:"estErrorNs,omitempty"`
	MaxErrorNs   int64     `json:"maxErrorNs,omitempty"`
	CheckedAt    time.Time `json:"checkedAt"`
}

// PHCStatus summarizes live PHC health and cross-timestamping state.
type PHCStatus struct {
	Device        string   `json:"device"`
	Interface     string   `json:"interface,omitempty"`
	FreqOffsetPPB float64  `json:"freqOffsetPPB"`
	FreqChanges   int      `json:"freqChanges"`
	StepCount     int      `json:"stepCount"`
	PrecisionNs   int64    `json:"precisionNs,omitempty"`
	RelFreqPPM    *float64 `json:"relFreqPPM,omitempty"`
}

// ChannelStatus summarizes live capture statistics for one channel.
type ChannelStatus struct {
	Name              string      `json:"name"`
	PHCIndex          uint32      `json:"phcIndex"`
	PHCPin            *uint32     `json:"phcPin,omitempty"`
	Edges             int         `json:"edges,omitempty"`
	Pulses            uint64      `json:"pulses"`
	LastTimestamp     *ptime.Time `json:"lastTimestamp,omitempty"`
	LastTRead         *time.Time  `json:"lastTRead,omitempty"`
	LastTPulse        *time.Time  `json:"lastTPulse,omitempty"`
	LastQErr          *float64    `json:"lastQErr,omitempty"`
	QErrMatched       uint64      `json:"qErrMatched,omitempty"`
	QErrMissed        uint64      `json:"qErrMissed,omitempty"`
	ReceiverKind      string      `json:"receiverKind,omitempty"`
	ReceiverSource    string      `json:"receiverSource,omitempty"`
	ReceiverConnected bool        `json:"receiverConnected,omitempty"`
	ReceiverLastMsg   *time.Time  `json:"receiverLastMsg,omitempty"`
	ReceiverError     string      `json:"receiverError,omitempty"`
	Sensor            string      `json:"sensor,omitempty"`
}

// SensorStatus summarizes the latest reading of one sensor.
type SensorStatus struct {
	Name      string     `json:"name"`
	Path      string     `json:"path"`
	Device    string     `json:"device,omitempty"`
	Celsius   *float64   `json:"celsius,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
	Stale     bool       `json:"stale,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// StatusSnapshot is the point-in-time status returned by /status and rendered on /.
type StatusSnapshot struct {
	Instance      string          `json:"instance"`
	Run           int             `json:"run"`
	StartTime     time.Time       `json:"startTime"`
	UptimeSeconds float64         `json:"uptimeSeconds"`
	StreamPath    string          `json:"streamPath"`
	MetaPath      string          `json:"metaPath"`
	StreamClients int             `json:"streamClients"`
	HistoryBlocks int             `json:"historyBlocks"`
	HistoryBytes  int             `json:"historyBytes"`
	NTP           NTPStatus       `json:"ntp"`
	PHC           PHCStatus       `json:"phc"`
	Channels      []ChannelStatus `json:"channels"`
	Sensors       []SensorStatus  `json:"sensors,omitempty"`
	Warnings      []WarningEntry  `json:"warnings,omitempty"`
}

type runStatus struct {
	mu         sync.RWMutex
	meta       *Metadata
	streamPath string
	metaPath   string
	ntp        NTPStatus
	phc        PHCStatus
	chans      []ChannelStatus
	chanByName map[string]int
	warnings   []WarningEntry
	sensors    *sensorSampler
	store      *recordStore
}

func newRunStatus(meta *Metadata, streamPath, metaPath string, ntpState *ntptime.State, sensors *sensorSampler, store *recordStore) *runStatus {
	rs := &runStatus{
		meta:       meta,
		streamPath: streamPath,
		metaPath:   metaPath,
		phc: PHCStatus{
			Device:        meta.PHC.Device,
			Interface:     meta.PHC.Interface,
			FreqOffsetPPB: meta.PHC.FreqOffset,
		},
		chans:      make([]ChannelStatus, len(meta.Channels)),
		chanByName: make(map[string]int, len(meta.Channels)),
		sensors:    sensors,
		store:      store,
	}
	if ntpState != nil {
		rs.ntp = ntpStatusFrom(ntpState, time.Now().UTC())
	}
	for i, ch := range meta.Channels {
		cs := ChannelStatus{
			Name:     ch.Name,
			PHCIndex: ch.PHCIndex,
			PHCPin:   ch.PHCPin,
			Edges:    ch.Edges,
			Sensor:   ch.Sensor,
		}
		if ch.Serial != "" {
			cs.ReceiverKind = "serial"
			cs.ReceiverSource = ch.Serial
			cs.ReceiverConnected = true
		} else if ch.TCP != "" {
			cs.ReceiverKind = "tcp"
			cs.ReceiverSource = ch.TCP
			cs.ReceiverConnected = true
		}
		rs.chans[i] = cs
		rs.chanByName[ch.Name] = i
	}
	return rs
}

func ntpStatusFrom(st *ntptime.State, now time.Time) NTPStatus {
	return NTPStatus{
		Synchronized: st.Synchronized,
		EstErrorNs:   st.EstError.Nanoseconds(),
		MaxErrorNs:   st.MaxError.Nanoseconds(),
		CheckedAt:    now,
	}
}

func (rs *runStatus) setNTP(st *ntptime.State) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.ntp = ntpStatusFrom(st, time.Now().UTC())
}

func (rs *runStatus) addWarning(msg string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if len(rs.warnings) >= maxStoredWarnings {
		copy(rs.warnings, rs.warnings[1:])
		rs.warnings = rs.warnings[:maxStoredWarnings-1]
	}
	rs.warnings = append(rs.warnings, WarningEntry{
		Time:    time.Now().UTC(),
		Message: msg,
	})
}

func (rs *runStatus) recordPulse(rec Record, hasReceiver bool, prec time.Duration, hasScale bool, scale float64) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if prec > 0 {
		rs.phc.PrecisionNs = prec.Nanoseconds()
	}
	if hasScale && scale != 0 {
		ppm := (1.0/scale - 1.0) * 1e6
		rs.phc.RelFreqPPM = &ppm
	}
	idx, ok := rs.chanByName[rec.Chan]
	if !ok {
		return
	}
	cs := &rs.chans[idx]
	cs.Pulses++
	ts := rec.Timestamp
	cs.LastTimestamp = &ts
	tr := rec.TRead
	cs.LastTRead = &tr
	if rec.TPulse != nil {
		tp := *rec.TPulse
		cs.LastTPulse = &tp
	}
	if hasReceiver {
		if rec.QErr != nil {
			q := *rec.QErr
			cs.LastQErr = &q
			cs.QErrMatched++
		} else {
			cs.QErrMissed++
		}
	}
}

func (rs *runStatus) recordStep() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.phc.StepCount++
}

func (rs *runStatus) recordFreqChange(freq float64) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.phc.FreqOffsetPPB = freq
	rs.phc.FreqChanges++
}

func (rs *runStatus) setReceiverState(chanName string, connected bool, errMsg string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if idx, ok := rs.chanByName[chanName]; ok {
		rs.chans[idx].ReceiverConnected = connected
		rs.chans[idx].ReceiverError = errMsg
	}
}

func (rs *runStatus) recordReceiverMsg(chanName string, t time.Time) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if idx, ok := rs.chanByName[chanName]; ok {
		u := t.UTC()
		rs.chans[idx].ReceiverLastMsg = &u
		rs.chans[idx].ReceiverConnected = true
		rs.chans[idx].ReceiverError = ""
	}
}

func (rs *runStatus) snapshot() StatusSnapshot {
	rs.mu.RLock()
	chans := make([]ChannelStatus, len(rs.chans))
	copy(chans, rs.chans)
	warnings := make([]WarningEntry, len(rs.warnings))
	copy(warnings, rs.warnings)
	snap := StatusSnapshot{
		Instance:      rs.meta.Instance,
		Run:           rs.meta.Run,
		StartTime:     rs.meta.StartTime,
		UptimeSeconds: time.Since(rs.meta.StartTime).Seconds(),
		StreamPath:    rs.streamPath,
		MetaPath:      rs.metaPath,
		NTP:           rs.ntp,
		PHC:           rs.phc,
		Channels:      chans,
		Warnings:      warnings,
	}
	rs.mu.RUnlock()
	if rs.store != nil {
		snap.StreamClients, snap.HistoryBlocks, snap.HistoryBytes = rs.store.stats()
	}
	if rs.sensors != nil {
		snap.Sensors = rs.sensors.snapshots()
	}
	return snap
}

//go:build linux

package phc

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"strconv"
	"time"
	"unsafe"

	"github.com/jclark/satpulse/gps/ptime"
	"golang.org/x/sys/unix"
)

type Clock struct {
	fd            int
	path          string
	caps          *unix.PtpClockCaps
	sysOffsetFunc func(*Clock, int) (MultiSample, error)
}

func Open(path string) (*Clock, error) {
	// clock_adjtime needs RDWR
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{
			Path: path,
			Op:   "open",
			Err:  err,
		}
	}
	clk := &Clock{
		fd:   fd,
		path: path,
	}

	err = clk.getCaps()
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return clk, nil
}

func (clk *Clock) Path() string {
	return clk.path
}

// ClockName returns the kernel's clock_name for the open device, even
// when it was opened through a symlink.
func (clk *Clock) ClockName() (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(clk.fd, &st); err != nil {
		return "", clk.wrapErr(err, "fstat")
	}
	dev := uint64(st.Rdev)
	path := fmt.Sprintf("/sys/dev/char/%d:%d/clock_name", unix.Major(dev), unix.Minor(dev))
	b, err := os.ReadFile(path)
	return string(bytes.TrimSpace(b)), err
}

func (clk *Clock) ExttsAvailable(timeout time.Duration) bool {
	pollFds := make([]unix.PollFd, 1)
	pollFds[0].Fd = int32(clk.fd)
	pollFds[0].Events = unix.POLLIN | unix.POLLPRI
	nFds, _ := unix.Poll(pollFds, int(timeout.Milliseconds()))
	return nFds == 1 && (pollFds[0].Revents&unix.POLLIN) != 0
}

func (clk *Clock) ReadExtts() (ptime.Time, uint32, error) {
	event, err := clk.readExtts()
	return ptpClockTimeToTimePHC(event.T), event.Index, err
}

// ReadExttsSubnano reads an external timestamp. NanoFrac is valid only for
// channels for which ExttsEnableSubnano returned subnano=true.
func (clk *Clock) ReadExttsSubnano() (ptime.SubnanoTime, uint32, error) {
	event, err := clk.readExtts()
	t := ptime.SubnanoTime{
		Nano: ptpClockTimeToTimePHC(event.T),
		// The patched kernel uses the reserved word as signed nsec_frac.
		NanoFrac: float64(int32(event.T.Reserved)) * 0x1p-32,
	}
	return t, event.Index, err
}

func (clk *Clock) readExtts() (unix.PtpExttsEvent, error) {
	event := unix.PtpExttsEvent{}
	size := int(unsafe.Sizeof(event))
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&event)), size)
	n, err := unix.Read(clk.fd, buf)
	if err != nil {
		return unix.PtpExttsEvent{}, clk.wrapErr(err, "read")
	}
	if n != size {
		return unix.PtpExttsEvent{}, clk.wrapErr(fmt.Errorf("unexpected number of bytes %d (expected %d)", n, size), "read")
	}
	return event, nil
}

// This is only safe when any ReadWorker has closed its tsEvents channel
func (clk *Clock) Close() error {
	return clk.wrapErr(unix.Close(clk.fd), "close")
}

const (
	PinFuncNone    PinFunc = unix.PTP_PF_NONE
	PinFuncExtts   PinFunc = unix.PTP_PF_EXTTS
	PinFuncPerout  PinFunc = unix.PTP_PF_PEROUT
	PinFuncPhysync PinFunc = unix.PTP_PF_PHYSYNC
)

func (clk *Clock) PinSetFunc(pinIndex uint32, pinFunc PinFunc, chanIndex uint32) error {
	pd := unix.PtpPinDesc{Index: pinIndex, Func: uint32(pinFunc), Chan: chanIndex}
	return clk.wrapErr(unix.IoctlPtpPinSetfunc(clk.fd, &pd), "ioctl(PTP_PIN_SETFUNC)")
}

func (clk *Clock) PinGetFunc(pinIndex uint32) (*PinDesc, error) {
	pd, err := unix.IoctlPtpPinGetfunc(clk.fd, uint(pinIndex))
	if err != nil {
		return nil, clk.wrapErr(err, "ioctl(PTP_PIN_GETFUNC)")
	}

	// Convert C-style zero-terminated string to Go string
	name := pd.Name[:]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}

	return &PinDesc{
		Name:  string(name),
		Index: pd.Index,
		Func:  PinFunc(pd.Func),
		Chan:  pd.Chan,
	}, nil
}

func (clk *Clock) PinCount() int {
	return int(clk.caps.N_pins)
}

// HasPins reports whether the clock has programmable pins.
func (clk *Clock) HasPins() bool {
	return clk.caps.N_pins > 0
}

func (clk *Clock) ExttsEnable(chanIndex uint32, enabled bool) (edges int, err error) {
	if !enabled {
		return 0, clk.exttsRequest(&unix.PtpExttsRequest{Index: chanIndex})
	}
	return enableExtts(chanIndex, 0, clk.exttsRequest)
}

// Non-standard Linux PTP extension, jclark/linux commit 23169f571cbe.
const ptpTimestampFrac = 1 << 5

// ExttsEnableSubnano requests fractional external timestamps, falling back
// to ordinary timestamps if the kernel or driver lacks the extension.
func (clk *Clock) ExttsEnableSubnano(chanIndex uint32) (edges int, subnano bool, err error) {
	return enableExttsSubnano(chanIndex, clk.exttsRequest)
}

func enableExttsSubnano(index uint32, request func(*unix.PtpExttsRequest) error) (edges int, subnano bool, err error) {
	edges, err = enableExtts(index, ptpTimestampFrac, request)
	if err == nil {
		return edges, true, nil
	}
	if errors.Is(err, unix.ENOTTY) {
		// REQUEST2 itself is unavailable.
		return 0, false, request(&unix.PtpExttsRequest{Index: index, Flags: unix.PTP_ENABLE_FEATURE})
	}
	// Unknown flag or unsupported driver.
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return 0, false, err
	}
	edges, err = enableExtts(index, 0, request)
	return edges, false, err
}

func enableExtts(index, extra uint32, request func(*unix.PtpExttsRequest) error) (int, error) {
	// Prefer rising only, then both edges. REQUEST2 requires an edge.
	for _, flags := range []uint32{unix.PTP_RISING_EDGE, unix.PTP_RISING_EDGE | unix.PTP_FALLING_EDGE} {
		rq := unix.PtpExttsRequest{Index: index, Flags: unix.PTP_ENABLE_FEATURE | flags | extra}
		err := request(&rq)
		if err == nil {
			return bits.OnesCount32(flags), nil
		}
		if !errors.Is(err, unix.EOPNOTSUPP) {
			return 0, err
		}
	}
	// The legacy ioctl ignores unknown flags and cannot guarantee a fraction.
	if extra != 0 {
		return 0, unix.EOPNOTSUPP
	}
	return 0, request(&unix.PtpExttsRequest{Index: index, Flags: unix.PTP_ENABLE_FEATURE})
}

// exttsRequest does either a PTP_EXTTS_REQUEST2 or a PTP_EXTTS_REQUEST ioctl, wrapping any error
// We are not trying to deal with older kernels that do not support PTP_EXTTS_REQUEST2 properly,
// (since that would require us not to use any of the unix.IoctlPtp functions).
// We are just trying to fix an issue with CM4/CM5 on some kernel versions (e.g. 6.16.7).
func (clk *Clock) exttsRequest(req *unix.PtpExttsRequest) error {
	// PTP_EXTTS_REQUEST2 is always strict: meaning that if we specify the edges we want to timestamp,
	// the driver will return EOPNOTSUPP if it cannot support that exactly.
	// PTP_EXTTS_REQUEST is not strict: the edges are just a hint.
	// Because of this:
	// https://lore.kernel.org/all/20250414-jk-supported-perout-flags-v2-1-f6b17d15475c@intel.com/
	// PTP_EXTTS_REQUEST2 will return EOPNOTSUPP on CM4/CM5 in some kernel versions e.g. 6.16.7
	// So only use PTP_EXTTS_REQUEST2 when we really need it - when we are specifying the edges we want to timestamp.
	otherFlags := req.Flags &^ unix.PTP_ENABLE_FEATURE
	if otherFlags != 0 {
		// In the latest kernel (6.16.7), PTP_EXTTS_REQUEST2 assumes PTP_STRICT_FLAGS,
		// but I am not sure if this has always been the case,
		// so add it in to be safe if we specify something other than just PTP_ENABLE_FLAGS
		req2 := *req
		req2.Flags |= unix.PTP_STRICT_FLAGS
		// use PTP_EXTTS_REQUEST2 ioctl
		return clk.wrapErr(unix.IoctlPtpExttsRequest(clk.fd, &req2), "ioctl(PTP_EXTTS_REQUEST2)")
	} else {
		// use older PTP_EXTTS_REQUEST ioctl
		return clk.wrapErr(ioctlPtpExttsRequest(clk.fd, req), "ioctl(PTP_EXTTS_REQUEST)")
	}
}

// ExttsMaskSingle sets the event mask of clk so that only timestamps from
// channel chanIndex enter its event queue. Since Linux 6.7 each open of a PHC
// has its own queue and mask, so this does not affect other readers. If the
// kernel does not support event masks, it does nothing, and ReadExtts returns
// timestamps from every enabled channel. Any failure once the mask has been
// cleared is an error, since the queue would otherwise receive no timestamps.
func (clk *Clock) ExttsMaskSingle(chanIndex uint32) error {
	return clk.ExttsMask([]uint32{chanIndex})
}

// ExttsMask sets the event mask of clk so that only timestamps from the
// given channel indices enter its event queue. If the kernel does not support
// event masks, it does nothing, and ReadExtts returns timestamps from every
// enabled channel.
func (clk *Clock) ExttsMask(chanIndices []uint32) error {
	err := ioctlPtpMaskClearAll(clk.fd)
	if errors.Is(err, unix.ENOTTY) {
		return nil
	}
	if err != nil {
		return clk.wrapErr(err, "ioctl(PTP_MASK_CLEAR_ALL)")
	}
	for _, idx := range chanIndices {
		if err := ioctlPtpMaskEnSingle(clk.fd, idx); err != nil {
			return clk.wrapErr(err, "ioctl(PTP_MASK_EN_SINGLE)")
		}
	}
	return nil
}

func (clk *Clock) ExttsChanCount() int {
	return int(clk.caps.N_ext_ts)
}

func (clk *Clock) PeroutChanCount() int {
	return int(clk.caps.N_per_out)
}

func (clk *Clock) GetTime() (ptime.Time, error) {
	var ts unix.Timespec
	err := unix.ClockGettime(clk.clockId(), &ts)
	if err != nil {
		return 0, clk.wrapErr(err, "clock_gettime")
	}
	return ptime.TimespecToTime(ts), nil
}

// PeroutEnable enables a periodic pulse on a channel.
// chanIndex is the index of the channel.
// period is the period of the pulse; 0 means disable the pulse
// width is the width of the pulse; 0 means use what driver provides
// startOffset is the offset from the top of the second to the start
func (clk *Clock) PeroutEnable(chanIndex uint32, period, width, startOffset time.Duration) error {
	req := unix.PtpPeroutRequest{
		Index:  chanIndex,
		Period: durationToPtpClockTime(period),
	}

	// Set duty cycle if width specified
	if width > 0 {
		req.Flags |= unix.PTP_PEROUT_DUTY_CYCLE
		req.On = durationToPtpClockTime(width)
	}

	// If period > 0, set start time to now + 2 seconds
	// Period of 0 disables the output
	if period > 0 {
		now, err := clk.GetTime()
		if err != nil {
			return err
		}
		startTime := now.Round(time.Second).Add(2*time.Second + startOffset)
		req.StartOrPhase = timespecToPtpClockTime(startTime.Timespec())
	}
	// Duty cycle won't work on the CM4/CM5 on a few kernels,
	// (similar problem with exttsRequest above)
	// but we cannot do anything about it in user space, since PTP_PEROUT_DUTY_CYCLE is
	// a PTP_PEROUT_REQUEST2 feature.
	return clk.wrapErr(unix.IoctlPtpPeroutRequest(clk.fd, &req), "ioctl(PTP_PEROUT_REQUEST2)")
}

// sysOffsetFuncs lists the ways SysOffset can sample the PHC and system
// clocks, most precise first.
var sysOffsetFuncs = []func(*Clock, int) (MultiSample, error){
	(*Clock).SysOffsetPrecise,
	(*Clock).SysOffsetExtended,
	(*Clock).sysOffsetBasic,
}

// SysOffset samples the PHC and system clocks with the most precise of
// PTP_SYS_OFFSET_PRECISE, PTP_SYS_OFFSET_EXTENDED and PTP_SYS_OFFSET that
// works. It uses an ioctl for good once it has worked and every ioctl before
// it is unsupported. An ioctl that fails for another reason is tried again
// on the next call, since the failure may be transient.
func (clk *Clock) SysOffset(nSamples int) (ms MultiSample, err error) {
	if clk.sysOffsetFunc != nil {
		return clk.sysOffsetFunc(clk, nSamples)
	}
	unsupported := true
	for _, f := range sysOffsetFuncs {
		ms, err = f(clk, nSamples)
		if err == nil {
			if unsupported {
				clk.sysOffsetFunc = f
			}
			return
		}
		// The kernel returns EOPNOTSUPP when the driver lacks the operation the ioctl
		// needs, and ENOTTY when it does not know the ioctl.
		unsupported = unsupported && (errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY))
	}
	return
}

func (clk *Clock) SysOffsetExtended(nSamples int) (MultiSample, error) {
	ms := MultiSample{}
	if nSamples <= 0 || nSamples > unix.PTP_MAX_SAMPLES {
		return ms, unix.EINVAL
	}
	buf, err := unix.IoctlPtpSysOffsetExtended(clk.fd, uint(nSamples))
	if err != nil {
		return ms, clk.wrapErr(err, "ioctl(PTP_SYS_OFFSET_EXTENDED)")
	}
	ms.PHC = make([]ptime.Time, nSamples)
	ms.Sys = make([]time.Time, nSamples*2)
	for i := 0; i < nSamples; i++ {
		ts := &buf.Ts[i]
		ms.Sys[i*2] = ptpClockTimeToTimeSys(ts[0])
		ms.PHC[i] = ptpClockTimeToTimePHC(ts[1])
		ms.Sys[i*2+1] = ptpClockTimeToTimeSys(ts[2])
	}
	return ms, nil
}

func (clk *Clock) SysOffsetPrecise(_ int) (MultiSample, error) {
	ms := MultiSample{}
	buf, err := unix.IoctlPtpSysOffsetPrecise(clk.fd)
	if err != nil {
		return ms, clk.wrapErr(err, "ioctl(PTP_SYS_OFFSET_PRECISE)")
	}
	ms.PHC = []ptime.Time{ptpClockTimeToTimePHC(buf.Device)}
	ms.Sys = []time.Time{ptpClockTimeToTimeSys(buf.Realtime)}
	return ms, nil
}

// sysOffsetBasic uses PTP_SYS_OFFSET, which works with every driver: the kernel
// brackets each read of the PHC with reads of the system clock.
func (clk *Clock) sysOffsetBasic(nSamples int) (MultiSample, error) {
	ms := MultiSample{}
	if nSamples <= 0 || nSamples > unix.PTP_MAX_SAMPLES {
		return ms, unix.EINVAL
	}
	buf, err := ioctlPtpSysOffset(clk.fd, uint32(nSamples))
	if err != nil {
		return ms, clk.wrapErr(err, "ioctl(PTP_SYS_OFFSET)")
	}
	ms.PHC = make([]ptime.Time, nSamples)
	ms.Sys = make([]time.Time, nSamples+1)
	for i := 0; i < nSamples; i++ {
		ms.Sys[i] = ptpClockTimeToTimeSys(buf.Ts[i*2])
		ms.PHC[i] = ptpClockTimeToTimePHC(buf.Ts[i*2+1])
	}
	ms.Sys[nSamples] = ptpClockTimeToTimeSys(buf.Ts[nSamples*2])
	return ms, nil
}

func ptpClockTimeToTimeSys(t unix.PtpClockTime) time.Time {
	return time.Unix(t.Sec, int64(t.Nsec))
}

func ptpClockTimeToTimePHC(t unix.PtpClockTime) ptime.Time {
	return ptime.Unix(t.Sec, int64(t.Nsec))
}

func (clk *Clock) AdjTime(d time.Duration) error {
	secs := int64(d) / 1e9
	nsecs := int64(d) % 1e9
	if nsecs < 0 {
		nsecs += 1e9
		secs -= 1
	}
	tx := unix.Timex{}
	tx.Modes = unix.ADJ_SETOFFSET | unix.ADJ_NANO
	tx.Time.Sec = kernelLong(secs)
	tx.Time.Usec = kernelLong(nsecs)
	_, err := clk.adjtimex(&tx, "(ADJ_SETOFFSET)")
	return err
}

func (clk *Clock) FreqOffset() (float64, error) {
	tx, err := clk.timexRead()
	if err != nil {
		return 0, err
	}
	// A tx.Freq of 1 means 2^-16 ppm
	return float64(tx.Freq) / 65.536, nil
}

func (clk *Clock) SetFreqOffset(fo float64) error {
	tx := unix.Timex{}
	tx.Modes = unix.ADJ_FREQUENCY
	newFreq := int64(fo * 65.536)
	tx.Freq = kernelLong(newFreq)
	_, err := clk.adjtimex(&tx, "(ADJ_FREQUENCY)")
	if int64(tx.Freq) != newFreq {
		return fmt.Errorf("error setting freq offset to %vppb (got %v)", fo, float64(tx.Freq)/65.536)
	}
	return err
}

// Maximum supported frequency offset adjustment in parts per billion
func (clk *Clock) MaxFreqOffset() float64 {
	return float64(clk.caps.Max_adj)
}

func (clk *Clock) getCaps() error {
	var err error
	clk.caps, err = unix.IoctlPtpClockGetcaps(clk.fd)
	return clk.wrapErr(err, "ioctl(PTP_CLOCK_GETCAPS)")
}

func (clk *Clock) timexRead() (*unix.Timex, error) {
	tx := unix.Timex{}
	_, err := clk.adjtimex(&tx, "")
	if err != nil {
		return nil, err
	}
	return &tx, nil
}

func (clk *Clock) adjtimex(timex *unix.Timex, opSuffix string) (int, error) {
	state, err := unix.ClockAdjtime(clk.clockId(), timex)
	return state, clk.wrapErr(err, "clock_adjtime"+opSuffix)
}

const clockfd = 3

func (clk *Clock) clockId() int32 {
	return (int32(^clk.fd) << 3) | clockfd
}

func (clk *Clock) wrapErr(err error, op string) error {
	if err == nil {
		return nil
	}
	return &os.PathError{
		Path: clk.path,
		Op:   op,
		Err:  err,
	}
}

const pathPrefix = "/dev/ptp"

func ClockPath(phcIndex int) string {
	return pathPrefix + strconv.Itoa(phcIndex)
}

func IfPHCIndex(ifname string) (phcIndex int, err error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		return 0, fmt.Errorf("could not create a socket: %w", err)
	}
	defer func() {
		err2 := unix.Close(fd)
		if err == nil {
			err = err2
		}
	}()
	tsInfo, err := unix.IoctlGetEthtoolTsInfo(fd, ifname)
	if err != nil {
		err = fmt.Errorf("ETHTOOL_GET_TS_INFO %s: %w", ifname, err)
		return
	}
	phcIndex = int(tsInfo.Phc_index)
	return
}

// durationToPtpClockTime converts a time.Duration to unix.PtpClockTime
func durationToPtpClockTime(d time.Duration) unix.PtpClockTime {
	sec := int64(d / time.Second)
	nsec := uint32(d % time.Second)
	return unix.PtpClockTime{Sec: sec, Nsec: nsec}
}

// timespecToPtpClockTime converts a unix.Timespec to unix.PtpClockTime
func timespecToPtpClockTime(ts unix.Timespec) unix.PtpClockTime {
	return unix.PtpClockTime{
		Sec:  int64(ts.Sec),
		Nsec: uint32(ts.Nsec),
	}
}

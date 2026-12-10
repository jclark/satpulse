# satpulselab: pulse capture for timing experiments

## Purpose

`satpulselab` is a new program, beside `satpulsed` and `satpulsetool`,
that collects the data of a timing experiment: the pulses on several
external timestamp channels of one PTP hardware clock (PHC), the
quantization error (`qErr`) that paired GNSS receivers report for their
pulses, and temperatures. It writes one stream of JSON Lines records, to
a file and over HTTP.

It only collects. Analysis and visualization are separate programs that
read the JSONL from the file or over HTTP, for example the tools of
[clock-model](https://github.com/jclark/clock-model) or a web
application.

The hardware it was conceived for is a multi-channel timestamping clock
(MCTC): a PHC in an FPGA with no network interface, some twenty
timestamp channels that all capture one free-running counter, and a
hardware cross-timestamp against the system clock. Used with such a
clock, `satpulselab` makes a multi-channel time interval counter into a
logging instrument. It is not specific to that clock.

Today the same data is gathered by running `satpulsetool sdp -i -j` or a
time interval counter logger, a `satpulsed` event log and a temperature
logger side by side, and merging the three afterwards by read time.
`satpulselab` does the merge as the data arrives.

## Decided

### The program

- A foreground program configured by a TOML file, in the manner of
  `satpulsed`, not of `satpulsewb`: no session, no token, no browser.
  It can be run by hand or under systemd through a template unit whose
  instance identifies the config file. It is not restarted
  automatically.
- One run is one experiment, in a single era. Every start is a new
  experiment, including a stop and a start of the same instance.
- It builds directly on `time/phc` and the `gps/` packages. It does not
  use `time/internal/phcsync`, `time/internal/timemsg` or
  `time/internal/ts`: those serve a clock that is being set and
  disciplined, which this is not.

### The PHC

- Any Linux PHC: one named by device path, or the PHC of a network
  interface, with pins where the PHC has them. Other timestampers (a
  TAPR TICC) are a possible later backend.
- A channel is an external timestamp channel of that PHC, with a
  required name.
- A channel may be marked as an oscillator: its signal is a divided
  oscillator, not a time pulse, so its phase is arbitrary and its
  frequency is what matters. The mark goes in the metadata, for
  programs that display the data.
- Nothing may adjust the PHC during a run: a PHC's timestamps follow
  its steps and its frequency adjustments. (This holds for the MCTC as
  well, whose driver keeps the clock's time in software over the
  counter.) `satpulselab` assumes it, watches for a step and for a
  change of the frequency adjustment, and warns.
- A PHC that can only timestamp both edges gives a record for each
  edge.

### The system clock

- A synchronized system clock is required, unlike `satpulsed`: `tRead`,
  `tPulse` and the matching of `qErr` rest on it. It is checked from
  the kernel's NTP state.

### The stream

Three kinds of record, told apart by their fields and not by a type
field. Each has a field that names what the record is about, with a
value that says which one: a pulse record has `chan`, a sensor record
has `sensor`, and a metadata record has `session`.

A pulse record follows clock-model's phase data format, so that its
tools read those records as they are:

- `chan`: the channel's name.
- `timestamp`: the PHC timestamp as a string of decimal seconds, not
  zeroed to the start of the run. The PHC interface gives whole
  nanoseconds today; the string takes more digits without a change of
  format.
- `tRead`: the system time at which the event was read.
- `tPulse`: the estimated system time of the pulse. A system/PHC pair
  is read immediately after each timestamp event, by the most precise
  method the PHC offers. The PHC time from the pulse to that reading,
  scaled by the relative frequency of the two clocks, is subtracted
  from the system time of the pair. The relative frequency comes from
  two consecutive pairs, so nothing is assumed about the rate of the
  pulses.
- `qErr`: nanoseconds, with the sign of `TimeMsg.PulseOffset`; present
  when the channel has a receiver and a message matched the pulse.

A sensor record is a reading of a sensor:

- `sensor`: the sensor's name.
- `temp`: the temperature, a number in degrees Celsius.
- `tRead`: the system time at which the sensor was read.

A metadata record is the first record of the stream and describes the
records that follow it, which are its session. It is on one line, as
every record is.

- `session`: a UUID that identifies the session. A client that
  reconnects tells from it whether it is reading the same session. It
  is a version 7 UUID, which begins with the time, so that sessions
  sort by when they started.

A later metadata record starts a new session and replaces the earlier
one completely: a change of metadata is a new session. `satpulselab`
writes one metadata record, so a run is one session.

### qErr

- Initially from pre-pulse messages only (UBX-TIM-TP and its like), so
  that a record is written as soon as its pulse is read.
- A message is matched to a pulse by second, as `satpulsed` does, with
  the pulse's second taken from the system clock because the PHC is
  not set: `tPulse` rounded to a second must equal the message's time.
  For a message with a TAI time, TAI-UTC is taken as a fixed 37 s; a
  message with only a UTC time is compared directly.
- A value above 100 ns is rejected, as in `satpulsed`. A pulse with no
  matching message has no `qErr`.
- Post-pulse `qErr` (Septentrio xPPSOffset, UBX-TIM-TOS) is deferred.
  It means holding a channel's record until its message arrives. The
  loss is small for now: in the mosaic-G5 captures under
  `gps/testdata/packets/septentrio` the offset stays below 0.7 ns.

### Receivers

A channel may have a GNSS receiver, reached in one of two ways.

- **A serial port that the experiment owns.** A per-channel flag makes
  `satpulselab` probe and configure the receiver as `satpulsed` does
  with a PHC, but asking only for what it needs: the time pulse, and
  the time-pulse message with its time in TAI (`PVTMsgTimePulse`,
  `PVTMsgTAI`). Without the flag the receiver is neither probed nor
  changed.
- **A `satpulsed` proxy over TCP, read only.** `satpulsed` owns the
  serial port, and `satpulselab` neither probes nor configures. This
  lets one receiver serve everything on a board at once: `satpulsed`
  disciplines another PHC from the pulse, chrony synchronizes the
  system clock from that PHC, and `satpulselab` timestamps the same
  pulse on a free-running clock and can record the disciplined PHC's
  output on a further channel. A `satpulsed` with a PHC enables the
  time-pulse message itself; one without does not, and the receiver is
  then configured beforehand with `satpulsetool gps`.

### Sensors

- Sensors are named and given by path. A sensor is typically named for
  what it measures.
- A sensor is read on its own, once a second, and each reading is a
  record of its own. Nothing about a sensor is put in a pulse record.
- The PHC and each channel may name one sensor, its preferred one: the
  sensor to show against that clock. The PHC names the sensor of its
  own clock's oscillator, and a channel the sensor of the oscillator
  whose signal it is. A sensor that nothing names is still read.
- Only temperature is read for now. The metadata says what each sensor
  measures, so that pressure or humidity can be added.

### The metadata

Constant metadata of the run, carried in the stream as its metadata
record: the session, the PHC, the configured channels, the sensors, and
for each receiver that `satpulselab` configured, its `ReceiverInfo` and
its configuration as read back from it. A receiver read through a proxy
has no `ReceiverInfo`. For each sensor it gives the path, the kernel's
name for the device, and what it measures.

The metadata does not say when the run started or which file holds it.
Those belong to the program's status, not to the experiment.

There are JSON schemas for the configuration file, a record and the
metadata.

### Delivery

- A local JSONL file and an HTTP interface, both, in one format: a
  metadata record, then pulse and sensor records. A run is a single
  file, with no separate file for the metadata, and a stream saved
  from HTTP is such a file.
- HTTP has two pages and no more. One is HTML, for people, showing the
  status and the metadata. The other is the stream: JSON Lines, not
  server-sent events.
- A program starts from the HTML page too. The page links to the
  stream, and embeds the status as JSON, which includes the path of
  the record file.
- The metadata record is a block of its own. It is written to the file
  when the run starts, and it is kept for the whole run, however short
  the history that is kept.
- Records are collected into blocks of 64 kB, a size and not a length
  of time, and each block is compressed once, when it is full. The
  same compressed block goes to the file, is kept in memory for HTTP
  clients, and is sent to them.
- The file is gzip, with a member for each block, so it is JSONL to any
  tool that reads gzip. A block is appended in a single write that is
  committed to the disk before it returns. The file is therefore a
  valid gzip file however the program stops, unless power fails during
  a write. The records of the block being filled are not in the file:
  they are lost if the program does not stop cleanly, which is
  accepted.
- Every HTTP connection gets the metadata record first, then the
  history, then the live records.
- A client that accepts gzip gets the stream as one gzip stream, made
  of the blocks as they were compressed followed by the live records.
  Other clients get plain lines.
- The blocks of the last while are kept in memory for clients that
  connect during a run: a number of seconds, a day unless configured.
  A client may ask for fewer seconds.
- Each instance has its own files, and each start writes a new one and
  never appends: the file name is the instance and the session. The
  names are therefore unique, and sort by when the runs started.
- Log files are not read back. Network clients do not read the log
  files either, so what a client that connects during a run sees of
  the earlier data is whatever is kept in memory for it.

### Sharing the PHC

- An experiment does not own the PHC: chrony must be able to keep using
  it as a time source while an experiment runs.
- `satpulselab` enables the channels it is configured with. On exit it
  disables them only if no other process has the device open;
  otherwise it disables nothing.

## Facts the design rests on

These were checked while the design was made and explain several of the
decisions.

The Linux PTP character device (checked in the 7.4 source):

- Enabling an external timestamp channel is device-wide. The core keeps
  no count and no owner: any descriptor opened for writing can disable
  a channel for everyone, and enabling an enabled channel is harmless.
- Closing the device disables nothing.
- Only the event queue and its channel mask are per open descriptor
  (since 6.7). The mask starts with every channel set.

The MCTC and its driver:

- Its timestamps are counter values converted with a software anchor
  and rate, which `adjfine`, `adjtime` and `settime` change.
- Its counter steps are 625 ps, delivered as whole nanoseconds.
- A hardware cross-timestamp takes about 0.4 ms, so one for each pulse
  suits pulse-per-second rates and not channels configured for
  hundreds of events a second.
- Channels that divide a 10 MHz input restart their divider when
  enabled, so disabling and enabling one moves the phase of its
  output.

In this repository:

- `time/phc` opens a PHC, enables channels, reads events and offers
  the system/PHC pair by the most precise ioctl that works
  (`Clock.SysOffset`), and reads the frequency adjustment
  (`Clock.FreqOffset`). Its `ExttsMaskSingle` selects one channel for a
  descriptor; several channels on one descriptor need an addition.
- `gps/lib/ntptime` reads the kernel's NTP state (`Get`).
- `time/lib/fuser` lists the processes that have a path open. It
  compares the path as given, without resolving symbolic links, and
  sees other users' processes only with enough privilege.
- `gps/app/gpsio`, `gps/app/gpscfg` and `gps/gpsreg` open a receiver,
  probe and configure it, and deliver its messages; `satpulsed`'s use
  of them is in `time/app/daemon`. `gpscfg.Configure` returns the
  `ReceiverInfo` and the applied properties. A target with nothing to
  set and nothing to get probes nothing.
- `satpulsed`'s receiver options (`GPSConfig` and its target) are in
  `time/app/daemon` and tied to the daemon's own features.
- `gpsio` opens serial devices and Unix sockets; it has no TCP client.
- UBX-TIM-TP is decoded with a TAI time when the receiver's time base
  is a GNSS and with a UTC time when it is UTC.

## Not decided

Left open on purpose. The implementation should take the simplest
choice that fits the rest of the repository, and say which it took.

- The TOML schema. The sketch below shows the intent only.
- The HTTP paths, and what the status page shows. As implemented, the
  status page is at `/` and the stream at `/stream`, the page's link to
  the stream is a `link` element with `rel="describes"`, and the status
  is in a `script` element with `id="satpulselab-status"`.
- What exactly a sensor's path names.
- Where warnings go beyond the log.
- At startup with an unsynchronized system clock: wait or refuse. What
  to do when synchronization is lost during a run.
- Which receiver options are exposed under `gps.` beyond `gps.config`
  and `gps.vendor` (e.g. `"casic"`). Fixed position, survey, and
  antenna cable delay are the candidates; a mobile mode is not needed.
- What a run does when a receiver fails to configure or stops sending.
- The package layout.

A sketch of a configuration, to show the intent:

```toml
[phc]
device = "/dev/ptp_mctc"       # or interface = "enp1s0"
sensor = "tcxo"                # the PHC's clock is the TCXO

[[channel]]
name = "f9t"
phc.index = 7                  # or phc.pin = 0
serial.device = "/dev/ttyS1"
serial.speed = 115200
gps.config = true

[[channel]]
name = "rb"
phc.index = 17
oscillator = true

[[sensor]]
name = "tcxo"
path = "/sys/bus/iio/devices/iio:device0"

[http]
listen = ":8080"
```

## Order of work

A suggestion, each step useful by itself:

1. The PHC alone: channels, `timestamp`, `tRead`, `tPulse`, the file,
   the checks of the system clock and of PHC adjustment, the exit
   rule.
2. HTTP: the stream, the metadata, the status page.
3. Temperature.
4. A receiver on an owned serial port, and `qErr`.
5. A receiver through a `satpulsed` proxy.

## Later

- Post-pulse `qErr`.
- Writing a metadata record after the first, for a change during a
  run.
- Pruning the metadata: `version` and `instance` describe the
  program's execution, not the experiment's setup.
- Other timestampers, such as a TAPR TICC.
- Sub-nanosecond timestamps, when the PHC interface carries them.
- Prometheus metrics; TimeLab output.

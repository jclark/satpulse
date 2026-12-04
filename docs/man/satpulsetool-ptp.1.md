# NAME

satpulsetool-ptp - check packet hardware timestamping on a network interface

# SYNOPSIS

**satpulsetool** [*global options*] **ptp** [**\-h**\|**\-\-help**]\
&nbsp;&nbsp;&nbsp;&nbsp;[**\-l**\|**\-\-listen**] [**\-\-hwtstamp**] [**\-s**\|**\-\-sync**]\
&nbsp;&nbsp;&nbsp;&nbsp;[**\-\-ptp\-minor\-version** **0**\|**1**]\
&nbsp;&nbsp;&nbsp;&nbsp;[**\-t**\|**\-\-timeout** *seconds*] [**\-j**\|**\-\-jsonl**]\
&nbsp;&nbsp;&nbsp;&nbsp;*interface*

# DESCRIPTION

The **satpulsetool** **ptp** command checks that hardware timestamping of packets works on the network interface *interface*, using PTP messages over UDP/IPv4.

Without **\-l** or **\-s**, it shows the timestamping capabilities of the interface:
its PHC, the timestamping it supports,
the tx types and receive filters its driver supports,
and its current tx type and receive filter.
It changes nothing and does not require root privileges.
Some drivers cannot report their current configuration without changing it; for these, it is not shown.

With **\-l**, it shows each PTP message multicast to UDP ports 319 and 320 on the interface:
to 224.0.1.129, or to 224.0.0.107 for the peer delay messages.
It does not show unicast messages, so it can run alongside **ptp4l(8)** without taking them from it.
Without **\-\-hwtstamp**, it changes nothing,
so messages have hardware receive timestamps only if another program, such as **ptp4l**, has enabled hardware timestamping on the interface.

With **\-s**, it enables hardware timestamping on the interface and sends test Sync messages, showing the hardware transmit timestamp of each.
The Syncs are sent to 224.0.1.129, every 1/8 second, each after the transmit timestamp of the previous one has arrived or has failed to arrive within 1 second.
They alternate between PTP versions 2.0 and 2.1, unless **\-\-ptp\-minor\-version** is given.
They are in domain 0, from a clockIdentity made of the interface's MAC address followed by the octets 0x54 0x53.
No Announce messages are sent.

Running **\-l** **\-\-hwtstamp** on one machine and **\-s** on another tests both transmit and receive timestamping without **ptp4l**.

**\-s** and **\-\-hwtstamp** enable hardware timestamping with transmit timestamps on and a receive filter for PTPv2 event messages, or for all packets if the driver uses that instead.
They leave it enabled.
This changes the configuration of the whole interface, so they should not be used while another program is using hardware timestamping on it.

**\-l** and **\-s** require root privileges.

# OPTIONS

**\-h**, **\-\-help**
: Show usage help for the **ptp** command.

**\-l**, **\-\-listen**
: Show the PTP messages received.
For each message, it shows the time it was read, its hardware receive timestamp if it has one,
or why the timestamp could not be read,
the local port, the source address and port,
and the messageType, version, domainNumber, majorSdoId, minorSdoId, sourcePortIdentity and sequenceId from its header.
It shows the bytes of a message too short for a PTP header in hex.

**\-\-hwtstamp**
: Enable hardware timestamping on the interface before listening.
Requires **\-l**.

**\-s**, **\-\-sync**
: Send test Sync messages and show the hardware transmit timestamp of each, and how long after sending it arrived.
At the end, it shows for each PTP version how many Syncs were sent, how many transmit timestamps arrived,
the minimum, median and maximum time they took to arrive,
and, once a Sync has been sent, whether the kernel supports explicit timestamp keys (`SCM_TS_OPT_ID`, Linux 6.13 and later).

**\-\-ptp\-minor\-version** **0**\|**1**
: Send only Syncs with PTP version 2.0 (**0**) or 2.1 (**1**).
Requires **\-s**.

**\-t**, **\-\-timeout** *seconds*
: Stop after *seconds*.
With **\-s**, it then waits for the transmit timestamp of the last Sync.
A value of 0 means run until interrupted.
The default is 10.
Requires **\-l** or **\-s**.

**\-j**, **\-\-jsonl**
: Write output in JSON Lines format.
Timestamps from the PHC are strings giving seconds and nanoseconds;
times read from the system clock are RFC 3339 UTC strings;
durations are numbers of seconds.
Without **\-l** or **\-s**, the object has an `interface` string, a `phc` string with the PHC's device path if it has one,
`timestamping`, `txTypes` and `rxFilters` arrays of names,
and, when the driver reports them, `txType` and `rxFilter` strings.
With **\-l**, a message object has an `interface` string, the time `t` it was read,
a hardware receive `timestamp` if it has one, a `timestampError` string if it could not be read, the local `port`, the `source` address and port,
and either a `header` object, with `messageType`, `versionPTP`, `minorVersionPTP`, `domainNumber`, `majorSdoId`, `minorSdoId`, `sourcePortIdentity` and `sequenceId`,
or a `data` string with the message's bytes in hex.
With **\-s**, a Sync object has an `interface` string, the `sequenceId` and `minorVersionPTP`,
and either the transmit `timestamp` and the `delay` until it arrived, or an `error` string;
a final summary object for each PTP version has an `interface` string, the `minorVersionPTP`,
`sent` and `timestamped` counts, `minDelay`, `medianDelay` and `maxDelay` if any timestamps arrived, and an `explicitKeys` boolean once a Sync has been sent.

# EXIT STATUS

**0**
: Success

**1**
: Error

**2**
: No data: no messages received with **\-l**, or no transmit timestamps received with **\-s**

# EXAMPLES

Show the timestamping capabilities of `eth0`:

    satpulsetool ptp eth0

Show the PTP messages on `eth0` for 10 seconds:

    sudo satpulsetool ptp -l eth0

Send test Syncs on `eth0` for 10 seconds:

    sudo satpulsetool ptp -s eth0

Test receive timestamping on `eth1` until interrupted, while another machine runs **\-s**:

    sudo satpulsetool ptp -l --hwtstamp -t 0 eth1

# SEE ALSO

**satpulsetool(1)**, **satpulsetool-sdp(1)**, **satpulsed(8)**, **ptp4l(8)**, **ethtool(8)**

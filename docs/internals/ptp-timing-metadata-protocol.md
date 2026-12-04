---
title: PTP timing metadata protocol
---

## Purpose

satpulsed can send a PTP server the timing metadata for the time it provides. {% include new-in.html version="0.4" %}
This page specifies the protocol, so that a PTP server other than SatPulse's can implement it.
satpulsed uses it instead of PTP management, which it uses only for ptp4l.

The protocol has two ends.
The GNSS end is satpulsed, which synchronizes the PHC to a GNSS receiver.
The PTP end is the PTP server, which advertises the PHC's time.

The protocol carries what IEEE 1588-2019 7.6.6 calls timing metadata:
the Grandmaster PTP Instance's `defaultDS.clockQuality` (8.2.1.3.1) and those `timePropertiesDS` members (8.2.4) that depend on the state of the Clock Source.
The other `timePropertiesDS` members are not sent.
The PTP end sets them itself.

## Connection

The protocol runs over a Unix domain stream socket.
The PTP end listens on it and the GNSS end connects to it.
Its path is given by `server.socketPath` in the `[ptp]` table of [satpulse.toml(5)]({% link man/satpulse.toml.5.md %}).
satpulsed has no default path.

The PTP end accepts one connection at a time.
It refuses another connection while one is open, by accepting it and closing it at once.

The GNSS end connects once it has metadata to send, which is when the PHC is first synchronized.
While it cannot connect, it tries again every 5 seconds, so either process can start first.
When the PTP end closes the connection, the GNSS end connects again after 5 seconds.

## Messages

The GNSS end sends a line of JSON, terminated by a newline, on connecting and again whenever the metadata changes.
Each line holds the complete metadata and replaces the previous one.
There is no handshake and nothing is acknowledged.
For example:

```json
{"clockQuality":{"clockClass":6,"clockAccuracy":33,"offsetScaledLogVariance":20061},"timeTraceable":true,"frequencyTraceable":true,"timeSource":32}
```

The members have the names the standard gives them, and each value has the standard's encoding as a JSON number or boolean:

- `clockQuality.clockClass`, an integer from 0 to 255
- `clockQuality.clockAccuracy`, an integer from 0 to 255; for example, 33 is within 100 ns
- `clockQuality.offsetScaledLogVariance`, an integer from 0 to 65535
- `timeTraceable`, a boolean
- `frequencyTraceable`, a boolean
- `timeSource`, an integer from 0 to 255; satpulsed always sends 32, which is GNSS

satpulsed sends clockClass 6 with `timeTraceable` and `frequencyTraceable` true while the PHC is synchronized.
When it loses synchronization, it sends clockClass 52 with clockAccuracy 0xFE and offsetScaledLogVariance 0xFFFF, which mean unknown, and `timeTraceable` and `frequencyTraceable` false.
The clockAccuracy and offsetScaledLogVariance it sends while synchronized come from the `[ptp]` table of `satpulse.toml`.

The PTP end ignores members it does not know, so that later versions of the GNSS end can add members.
It closes the connection if a line is not a JSON object with each of these members, with a value of the type given above.
It may also close the connection if a line is too long.
The lines satpulsed sends are less than 200 bytes.

## PTP end behaviour

Until the first metadata arrives, the PTP end advertises the values of a clock with no traceability:
clockClass 248, clockAccuracy 0xFE, offsetScaledLogVariance 0xFFFF, timeSource 0xA0, which is internal oscillator, and `timeTraceable` and `frequencyTraceable` false.

When the connection closes, the PTP end has lost its source of timing metadata.
If it was advertising a traceable time, it then advertises clockClass 52, with clockAccuracy 0xFE, offsetScaledLogVariance 0xFFFF, and `timeTraceable` and `frequencyTraceable` false.
These are the values satpulsed itself sends when it loses synchronization.
The connection closes whenever the GNSS end exits, including when it crashes.

Before listening, the PTP end checks what is at the socket path.
If it is a socket that refuses a connection, it is stale and the PTP end removes it.
If another PTP end accepts the connection, or the path is something other than a socket, it refuses to start.

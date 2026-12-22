---
title: "DE25-Nano part 4: building a multi-channel PTP hardware clock"
series: de25-nano
---

The FPGA design described in parts 2 and 3 uses only about 5% of the FPGA's logic capacity.
So that led me the question of what use could we put the rest of it too.

{% include series.html %}

## Comparing GNSS receiver's timing performance

In the course of developing SatPulse,
I have built up a collection of many dozens of GNSS receivers,
with costs ranging from $5 to $500.
But I don't have a very good idea of how their timing performance compares.
SatPulse reports the offsets between the PHC and PPS timestamps,
and that gives some insight.
But the reported offsets are a consequence not just of the GNSS PPS signal,
but also of the PHC oscillator characteristics and PHC timestamping performance.
It also tells you nothing about the absolute accuracy of the PPS signal.

I have a TAPR TICC, which is a delightful device,
but the basic model allows you to compare only two GNSS receivers.
This gives useful information about how they differ,
but not much insight into which is right.
You can also use it to compare the GNSS receiver against an oscillator.
This gives useful insight into the short-term jitter,
but gives no insight at all into the behaviour over a 24 hour period.
Even with a Rubidium oscillator, I found I was mostly measuring
how sensitive the Rubidium oscillator was to ambient temperature
(the answer is more than you might expect).

What I really want to do is to be able to compare lots and lots of GNSS receivers at once.
This would make it practical to run multi-day tests on many GNSS receivers.

The DE25-Nano has 2 40-pin headers, so my initial thought was:
let's try and build a multi-channel time interval counter (TIC).
Such a device could be used for comparing PTP clients also.
For both PTP and GNSS purposes we don't need the ultimate precision.
Being able to compare timestamps with 1 ns accuracy is good enough.

The NetTimeLogic PPS Analyzer is an example of a commercial product
providing this sort of functionality.

## TIC as multi-channel PHC

A traditional time interval counter is a standalone piece of equipment,
which output timestamps over a serial or USB interface.

But with an SoC FPGA, a different model is natural:
you want to create a hardware device in the FPGA
and then create a Linux kernel driver that exposes it as a device in Linux,
ideally using a standard interface.
This allows you deeply integrate the device with Linux.

The kind of Linux device that does hardware timestamping is the PTP hardware clock.
It might seem strange to have a PTP hardware clock without PTP being involved at all.
But there is already a precedent for this: the OCP Time Card.
The Time Card is exposed to Linux as a PHC:
the Ethernet interface that does PTP is completely separate.
To use a PHC as a TIC,
the key is that you need one PHC with multiple external timestamping channels,
so that all the PPS inputs can be compared using a common time base.

Designing the TIC as a multi-channel PHC
makes it useful for other things:
satpulsed can discipline it from a GNSS PPS,
allowing it to be used as a source of time for PTP;
chrony can use it as a source of time for NTP.
In general, any precision timing Linux application can immediately plug into it.

Using a standard interface also pays off for higher-level layers.
Any software that your write for analyzing PTP or GNSS performance
on top of this can work with other PHC implementations,
although the number of channels will be rather limited:
the Intel i210 and i226 have two timestamping channels,
but the OCP Time Card has 6.

## Timestamping hardware

Although one of the main motivations for SatPulse was taking advantage of hardware timestamping,
I have to admit that I had really no idea what this involved at the silicon level.
It turns out that the basic functionality is very simple.

The basic idea is that you have a 64-bit counter that ticks at 400MHz
(the same as the EMAC's clock).
When an edge is detected, it captures the value of the counter in a FIFO,
and raises an interrupt.


### Getting to nanosecond resolution


### Cross-timestamping

## Other features

Periodic output

UARTs

## Kernel driver


## Verification

## What's next

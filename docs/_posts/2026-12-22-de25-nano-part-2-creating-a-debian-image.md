---
title: "DE25-Nano part 2: creating a Debian image"
date: 2026-12-22 20:55:00 +0700
series: de25-nano
header:
  image: /assets/images/de25-nano-hdmi-console.png
  teaser: /assets/images/de25-nano-hdmi-console.png
---

The [DE25-Nano](https://www.terasic.com.tw/cgi-bin/page/archive.pl?Language=English&No=1384) comes with a 32GB microSD card with a modified Ubuntu 22.04 and Linux 6.12.
Altera also published their own [Linux GSRD](https://altera-fpga.github.io/latest/embedded-designs/agilex-5/terasic/de25-nano/gsrd/ug-baseline-de25-nano/) (Golden System Reference Design),
which is a Yocto image based on their fork of Linux 6.18.

I want to make it possible for others to use the work I have done,
but neither of these is a suitable basis for running a Linux system long-term.

I should say up front that this work was done with AI assistance
(as was everything in this series).
This post has been written entirely by me
(although I had AI check it for errors).

{% include series.html %}

## Mainline Linux

My goal for any board I own is to have it be supported by mainline Linux:
be able to use mainline Linux with no patches.
This requires work to ensure that any needed patches get upstreamed.
Ideally the vendor should be doing this, and Altera does a decent job,
but Terasic not so much.

It turns out that all that is needed to get mainline Linux to boot
is a device tree.
Taking Altera's device tree as the starting point,
and applying some changes from Terasic's was sufficient to get things working.
Fortunately, another user, Alexandra Østermark, submitted a [patch](https://lore.kernel.org/all/20261126-de25-nano-v2-0-02e43ba72681@gmail.com/) to add
a device tree for the DE25-Nano.
I was able to provide a few tweaks based on my experience,
and the patch was accepted and should be in Linux 7.5.

I found one nasty kernel bug, unrelated to PTP: occasionally my downloads got corrupted.
Turns out that due to PPPoE/ISP weirdness, my packets were getting split,
which tickled a bug in the split header handling in the Synopsys MAC IP.
A [fix](https://github.com/torvalds/linux/commit/aad22dd62f2ee666ed8f750a56f94d982240c9ef) for that is now in Linux 7.4-rc6.

## Loading the FPGA bitstream

The source code for an FPGA is called the FPGA design.
The design is synthesized into a binary image which is then loaded at runtime.
Altera calls the SoC part of the SoC FPGA the Hard Processor System (HPS).
The binary image specifies two things:
the SoC settings, i.e. how the HPS connects to the FPGA,
and the FPGA bitstream describing the FPGA circuits.
As shipped, the DE25-Nano has a single image stored in flash
that contains both of these.
The Agilex firmware starts the FPGA fabric and then the ARM cores.
This boot mode is called FPGA first.

The intended method of changing the image
is to use Quartus Pro to synthesize the FPGA design
and to reflash the board over USB using JTAG.
If somebody just wants to use an existing FPGA design,
this is inconvenient.
Although Quartus Pro is free for the DE25-Nano,
it comes with a lot of baggage:
it is a 17GB download, 38GB installed;
downloads require an Altera account
(though you can sidestep this by using the Docker image);
it needs a hefty x86 PC (Linux or Windows);
and it needs a per-machine license.

Altera supports another boot mode called HPS first,
which is much more convenient.
The FPGA design is split into two parts:
the HPS image with the SoC settings
and the FPGA bitstream.
The HPS image is still stored in flash,
but the FPGA bitstream is stored on disk.
On boot, the Agilex firmware reads the HPS image,
uses that to set up the SoC and then
hands over to U-Boot.
U-Boot reads the FPGA bitstream from a FAT partition
and then feeds it to the Agilex firmware which starts the FPGA fabric.
U-Boot then boots Linux as normal.
The big advantage is that you only have to reflash when the HPS settings change.

This by itself doesn't solve my problem:
a user would still have to download Quartus Pro to flash the HPS image.
It turns out that while U-Boot is running,
a request can be made to the Agilex firmware to write the flash,
even when the system was booted in FPGA first mode.
I therefore modified U-Boot to add a command to write the flash.

Once we are in HPS first mode, things can be easier.
The ingredients are as follows:

- the HPS image has a flag telling the Agilex firmware to hand over the QSPI flash to the SoC
- the device tree has a node for the QSPI flash, but it is initially disabled
  (otherwise it won't boot with the Terasic flash image)
- the U-Boot board-specific code for the DE25-Nano enables the device tree node
  when it gets the QSPI flash from the Agilex firmware

With that, the QSPI flash appears in Linux as a /dev/mtd0 device,
which can be read from and written to as normal.

To make this all convenient for users, there is a de25-fpga script
for switching between HPS images and FPGA bitstreams.

## Fan controller

The board comes with a fan.
Running the Terasic image, it is annoyingly loud.
It is controlled by a TI AMC6821 on an I2C bus
that is wired to the FPGA pins.
Linux already has an amc6821 driver for this.
So we can make the fan work nicely under Linux by:

- routing an I2C controller on the SoC to the FPGA fabric
- wiring the I2C controller's signals to the FPGA pins used by the I2C bus
- adding a device tree overlay for the controller (turns out the PWM polarity needs to be inverted)
- adding a udev rule to set a fan curve

## HDMI output

This is where things start to get interesting.

The DE25-Nano has an ADV7513 HDMI transmitter,
but the Terasic factory image cannot produce HDMI output.
This is by design:
there is no video controller driving the HDMI transmitter.
The idea is that you are supposed to provide your own IP block
to do the necessary video processing.
Altera has a suitable IP block, but it isn't free.

The HDMI transmitter receives the data for each pixel in parallel on 24 wires,
representing the colour in RGB888 format.
Each video mode has a standard set of timings.
The best video mode that the ADV7513 supports is 1080p60.
In this mode, there are 60 frames a second,
and each frame has 2200 x 1125 cycles.
This is enough for 1920 x 1080 pixels plus some extra for CRT-like blanking and sync periods.
There is also a clock wire carrying the 148.5MHz clock (2200 x 1125 x 60Hz).
Both the pixel wires and the clock wire are connected to the FPGA.
The HDMI transmitter doesn't do any buffering.
On each cycle, it samples the wires and then transmits the data for a pixel.
So the FPGA logic has to deliver each pixel at precisely the right time
(each cycle is about 6.7ns).

I wanted to make this work without requiring a custom Linux driver.
Linux has a simplefb driver designed for this type of thing.
On the Linux side, each pixel is represented by a 32-bit word in XRGB format (8 bits unused),
in a single 1920 x 1080 array.
The framebuffer memory is in HPS RAM.
Accessing memory on the HPS side from the FPGA side goes through an FPGA-to-SDRAM bridge,
and there can be small delays.
So the FPGA logic has to have a FIFO buffer so that the data can be presented to the HDMI transmitter on time.
This whole process of scanning the framebuffer and writing to the display transmitter is called scanout,
and the block of logic is a display scanout controller.

I have never written a line of Verilog in my life.
If I had to code this up myself, it would probably have taken me months to learn enough to do it.
In reality, I wouldn't have bothered: it is not essential to the overall project,
and I would have just made do with the serial console.
But we live in extraordinary times.
My initial prompt to my coding agent (I don't remember if I used Opus 5.5 or Fable 5.2)
was pretty much "Write the SystemVerilog to produce HDMI output. Make no mistakes."
And it worked! It's about 250 lines of code.
There was a certain amount of manual work where it asked me to look at the screen,
and tell it what I saw. This was to determine the necessary FIFO buffer size
and the skew between the signals on the pixel wires and the clock wire.
It reminded me of the good old days of XFree86 Modelines.
In hindsight, I should have just connected up a USB video capture card,
so the agent could work through this itself.
I subsequently used [SymbiYosys](https://github.com/YosysHQ/sby) to formally verify it.

The ADV7513 also has an I2C connection on the same I2C bus as the fan controller,
which is used for configuration.
The Linux adv7511 driver supports the ADV7513 but it can't be used with the simple framebuffer.
So the ADV7513 configuration is handled by having a systemd unit that uses i2c-tools
to write the necessary configuration settings.

The goal here was to use the simplest approach that works,
and I think it succeeds. But it has some limitations:

- only one fixed video mode is supported
- there is no protection against what is called screen-tearing,
  which is the effect when the Linux side modifies the framebuffer while the FPGA side is scanning it
- under extreme memory contention, it is possible for the FPGA side not to get data fast enough
  (switching to RGB888 format would help but not completely cure this);
  when this happens there can be frames with black pixels
- incompatibility with modern Wayland-based desktops, which need DRM/KMS support
  (although I think we could switch to simpledrm to enable this)

Macnica, Altera's Japanese distributor,
provide an [image](https://malt.zendesk.com/hc/en-us/articles/55726472185881) based on Yocto Linux with an Xfce desktop.
Their approach is also based on simplefb.
The big difference is that they use Altera's paid Video IP: unless you have a license,
you can only compile an evaluation image that works for an hour.
Another difference is that they configure the ADV7513 via a U-Boot command.

Now that I understand things a bit better, I believe there may be a better approach,
which would remove some of these limitations, at the cost of some complexity.

## Debian packaging

The final part of the work is to package this all up nicely,
so it can all be easily installed.

There are four stages:

- Put all the bits into deb packages
- Use mmdebstrap to create a root filesystem from our custom packages and Debian Trixie packages
- Assemble the FAT boot partition and root filesystem into a compressed raw image
- Put our packages into an APT repository (hosted on GitHub Pages), which is referenced from the APT configuration in the root filesystem

The deb packages are as follows:

- `de25-nano-hps-image-base` contains the HPS image (`base` is the name of the HPS image)
- `de25-nano-u-boot` contains U-Boot based on Terasic's U-Boot fork, with TF-A from Altera (with some patches)
- `de25-nano-core-base` has the FPGA bitstream and associated device tree overlay
- `linux-image-de25-nano` is a metapackage with the Linux kernel, modules and device tree
- `de25-nano-fpga-tools` contains the de25-fpga script, fan-curve udev rule, and HDMI systemd unit
- `de25-nano-archive-keyring` has the APT sources file and signing key

The result is available in my [de25-nano-debian](https://github.com/jclark/de25-nano-debian) repository.
This also includes the PTP support, which I will discuss in the next part.

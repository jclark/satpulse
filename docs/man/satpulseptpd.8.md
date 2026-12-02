# NAME

satpulseptpd - minimal PTP grandmaster server

# SYNOPSIS

**satpulseptpd** [**\-h**\|**\-\-help**] [**\-V**\|**\-\-version**] [**\-v**\|**\-\-verbose**] [**\-w**\|**\-\-wait**]\
&nbsp;&nbsp;&nbsp;&nbsp;[**\-f**\|**\-\-config\-file** *path*]

# DESCRIPTION

**satpulseptpd** is a minimal Linux PTP grandmaster server that distributes time from a PTP hardware clock (PHC) synchronized by **satpulsed(8)** over a network interface using hardware packet timestamps.

It operates as a two-step, end-to-end (E2E), multicast UDP/IPv4 (224.0.1.129, ports 319 and 320) PTP grandmaster without the best master clock algorithm (BMCA). It receives grandmaster quality and traceability updates from **satpulsed(8)** and supports both PTPv2.0 and PTPv2.1.

Configuration is shared with **satpulsed(8)** in **satpulse.toml(5)** (`[phc]`, `[ptp]`, and `[ptp.server]`).

**satpulseptpd** does not fork itself into the background. It should normally be run using **systemd(1)** as a `Type=simple` service (`satpulseptpd.service`).

# OPTIONS

**\-h**, **\-\-help**  
: Show help.

**\-V**, **\-\-version**
: Show version information.

**\-v**, **\-\-verbose**
: Log more information.

**\-w**, **\-\-wait**
: Wait up to 30 seconds for the network interface to exist. This would typically be used in a systemd service file.

**\-f**, **\-\-config\-file** *path*
: Configuration file. This option may be repeated, and the first file that exists is used.

# ENVIRONMENT

**SATPULSE_CONFIG_FILE**
: Default configuration file path if **\-f** option is not specified.

# FILES

**/etc/satpulse.toml**
: Default configuration file.

# EXAMPLES

Start the server with the normal configuration file:

    satpulseptpd -f /etc/satpulse.toml

Run in verbose mode while waiting for the network interface:

    satpulseptpd --wait --verbose -f /etc/satpulse.toml

# EXIT STATUS

**0**
: Successful termination or help/version requested.

**1**
: Runtime error.

**64** (EX_USAGE)
: Command line usage error.

**77** (EX_NOPERM)
: Permission denied.

**78** (EX_CONFIG)
: Configuration file error.

Normally, the systemd unit file for **satpulseptpd** should specify that it should not be automatically restarted with exit codes 64, 77, and 78.

# SEE ALSO

**satpulse.toml(5)**, **satpulsed(8)**, **satpulsetool(1)**, **systemd(1)**, **ptp4l(8)**

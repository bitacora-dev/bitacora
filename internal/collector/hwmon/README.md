# hwmon collector

The `hwmon` collector reads Linux `/sys/class/hwmon` every ten seconds and
emits three gauges. It only reads sysfs files and the `device` link of each
hwmon directory; it never runs a command. It requires the `hw.hwmon`
capability, so the runtime disables it visibly on a host without hwmon devices
instead of emitting invented zero values.

| Metric | Source | Labels |
| --- | --- | --- |
| `bitacora_cpu_temperature_celsius` | `tempN_input` of `coretemp`, `k10temp`, `zenpower` | `chip`, `sensor` |
| `bitacora_fan_speed_rpm` | every `fanN_input` | `chip`, `device`, `sensor` |
| `bitacora_hwmon_temperature_celsius` | every other `tempN_input` (board, chipset, NVMe, NIC, ...) | `chip`, `device`, `sensor` |

`chip` is the driver-provided `name`. `sensor` is the `tempN_label` or
`fanN_label` file, lower-cased with spaces turned into underscores; `tempN` or
`fanN` is used only when the driver exposes no label. `device` is the last
element of the hwmon directory's `device` link (`nvme0`, `nct6775.656`,
`0000:0d:00.0`): two NVMe drives both report chip `nvme` and sensor
`composite`, and only the device tells them apart. A virtual chip without a
`device` link (for example `acpitz`) carries no `device` label. No label ever
includes the unstable `hwmonN` directory number.

`bitacora_cpu_temperature_celsius` keeps its original two labels: alert rules
(ADR-0009) already reference it.

Unreadable or absent inputs are omitted. A fan that the driver reads as `0`
is emitted as `0`: a stopped fan the sensor reports is a fact. A fan header
without a `fanN_input` is never emitted, so a host without fan sensors has no
fan series at all.

## Series cap and drop priority

The collector emits at most 128 series per host, well below ADR-0006's
2,000-series budget. When a host exposes more, series are kept in this
order and the tail is dropped, so the last tier is the first to go:

1. CPU temperatures — the CPU panel and the ADR-0009 example alert use them.
2. Fan speeds — one per header, rarely more than a dozen.
3. Every other temperature — the most numerous family, since every disk and
   add-in card can bring its own chip.

Inside each tier, series are ordered by `chip`, `device`, and `sensor`, so the
surviving set does not change when a reboot renumbers the `hwmonN`
directories.

The filesystem walk is implemented by `internal/hwmon` and is also used by the
ADR-0011 black box. The black box continues to read every temperature at 1 Hz;
this collector's 10-second schedule does not alter that independent sampler.

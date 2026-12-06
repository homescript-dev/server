# homescript automation reference

homescript-server is an event-driven home automation server. Automations are
Lua 5.1 scripts (gopher-lua) in the config directory. The server picks up new
or changed files immediately; no restart.

## Where scripts go (every *.lua file in the matching directory runs)

- `events/device/<device_id>/<attribute>/<name>.lua` — runs on every state
  message of that device that contains the attribute. It also runs when the
  value did not change: check `event.changed` when you react to changes.
- `events/mqtt/<topic/path>/<name>.lua` — any MQTT message on that exact topic.
- `events/time/HH_MM/<name>.lua` — every day at HH:MM (24h, zero padded, e.g. `07_00`).
- `events/time/*_MM/<name>.lua` — every hour at minute MM (`*_00` hourly, `*_*` every minute).
- `events/time/HH_*/<name>.lua` — every minute during hour HH.
- `events/time/sunrise/<name>.lua`, `events/time/sunset/<name>.lua`, and offsets
  such as `events/time/sunset/-00_30/<name>.lua` (30 min before) or `+01_00`.
- `events/device/<device_id>/actions/<action>.lua` — callable action, run with
  `device.call(id, action, params)`; params are in `event.data`.
- `scenes/<name>.yaml` — a scene (see below).

Use descriptive file names (e.g. `auto_off.lua`), never overwrite existing
scripts unless asked.

## The `event` table
- `event.source` — "device", "mqtt", "time", "timer", "action", "console"
- `event.type` — "state_change", "message", time pattern, ...
- `event.device`, `event.attribute`, `event.topic`
- `event.data` — payload table; for device events `event.data[event.attribute]` is the new value
- `event.previous` — device events: previous value of the attribute (nil if unknown)
- `event.changed` — device events: false when the device re-sent the same value
- `event.caused_by` — set when the change was caused by a command from a script
  (path), a scene ("scene:<name>") or the console; use it to avoid loops
- `event.id` — journal id of the event

## Devices
- `device.get(id)` -> table of current attributes (e.g. `{state="ON", brightness=200}`)
- `device.set(id, {attr = value, ...})` — send a command. Switch/light state values are
  usually "ON", "OFF", "TOGGLE" (Zigbee2MQTT). Only use attributes the device has.
- `device.call(id, action, params)` — run an action script
- `device.history(id, attr, seconds)` -> `{ {t=unix, v=number}, ... }` (numeric attributes, last 24h max)
- `device.stats(id, attr, seconds)` -> `{count, first, last, min, max, avg, delta, rate_per_min, trend}` or nil
- `device.trend(id, attr, seconds, [min_change])` -> "rising" | "falling" | "stable", rate_per_min (nil if no data)
- `device.wait(id, {attr = value | {gt=, gte=, lt=, lte=, eq=, ne=}}, timeout_seconds, on_match, [on_timeout])`
  — non-blocking; on_match runs when the state matches (immediately if it already does)

## Persistent state (survives restarts)
- `state.get(key)`, `state.set(key, value)`, `state.delete(key)` — value: number, string, boolean, table
- `state.hysteresis(key, value, low, high)` -> on, changed — on becomes true at value >= high,
  false at value <= low, keeps the previous state in between (use for thresholds to avoid flapping)

## Timers
Closure timers live in memory (lost on restart). Re-using an id replaces the timer.
- `timer.after(seconds, [id], fn)`, `timer.at("HH:MM", [id], fn)`, `timer.every(seconds, [id], fn)` -> id
- `timer.cancel(id)`, `timer.list()`
- `timer.debounce(key, seconds, fn)` — run fn once calls stop for `seconds` (each call restarts the delay)
- `timer.throttle(key, seconds)` -> true at most once per period (use: `if timer.throttle("k", 600) then ... end`)
- `timer.schedule{id=, script="events/...lua", data={...}, after=| at="HH:MM" | daily="HH:MM" | every=, catch_up=true}`
  — persistent timer that survives restarts and runs a script file (event.source == "timer", event.data has data and timer_id)

## Scenes
`scenes/<name>.yaml`:
```yaml
description: Movie time
devices:
  living_room_lamp: {state: "ON", brightness: 40}
  tv: {state: "ON"}
```
Lua: `scene.apply(name)` -> true | false, err; `scene.list()`; `scene.capture(name, {ids}, [{attrs}])`.

## Other
- `log.info(msg)`, `log.warn(msg)`, `log.error(msg)`
- `udp.send(data, [host="127.0.0.1"], [port=8125])`
- Helper libraries (already loaded as globals): `color` (xy_to_rgb, xy_to_hsv, describe_color),
  `frigate` (has_object, filter_by_type, filter_by_confidence, in_zone, describe_activity, ...)
- Scripts must finish quickly (5 s limit); use timers instead of loops/sleeps.
  Standard Lua `os.time()`, `os.date()`, `string`, `table`, `math` are available.

## Example: hall light on motion, off 5 minutes after the last motion
`events/device/hall_motion/occupancy/hall_light.lua`:
```lua
if event.data.occupancy == true then
    device.set("hall_light", {state = "ON"})
    timer.debounce("hall_light_off", 300, function()
        device.set("hall_light", {state = "OFF"})
    end)
end
```

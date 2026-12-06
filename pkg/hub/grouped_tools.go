package hub

import (
	"encoding/json"
	"fmt"
	"strings"

	"nexus/pkg/hub/bluetooth"
)

// Grouped tool names offered to Gemini Live when Config.GroupedTools is true.
const (
	groupedMusicTool    = "music"
	groupedDeviceTool   = "device"
	groupedScheduleTool = "schedule"
)

// toolAvail describes which underlying tools are available in a voice session.
type toolAvail struct {
	musicTools bool
	btTool     bool
	boardTools map[string]bool
}

func (v *voiceSession) toolAvailLocked() toolAvail {
	return toolAvail{
		musicTools: v.musicTools,
		btTool:     v.btTool,
		boardTools: v.boardTools,
	}
}

func groupedDeclsToAny(decls []map[string]any) []any {
	out := make([]any, len(decls))
	for i, d := range decls {
		out[i] = d
	}
	return out
}

type groupedActionDef struct {
	action    string
	realTool  string
	hubOwned  func(toolAvail) bool // true if hub handles it even without boardTools[realTool]
	descLine  string
	fixedArgs map[string]any
	required  []string
	args      []string
	validate  func(map[string]any) string
}

type groupedGroupDef struct {
	name    string
	summary string
	actions []groupedActionDef
}

type propSpec struct {
	typ  string
	desc string
	enum []string
}

var groupedPropSpecs = map[string]propSpec{
	// music
	"query":    {typ: "STRING", desc: "Song title and/or artist, or a genre, e.g. 'Blinding Lights' (for play)."},
	"when":     {typ: "STRING", desc: "'now' (default) or 'next' (for play).", enum: []string{"now", "next"}},
	"target":   {typ: "STRING", desc: "'here' or a speaker's name; omit to list speakers or target where music plays."},
	"autoplay": {typ: "STRING", desc: "'on' or 'off'; omit to leave unchanged (for settings).", enum: []string{"on", "off"}},
	"caching":  {typ: "STRING", desc: "'on' or 'off'; omit to leave unchanged (for settings).", enum: []string{"on", "off"}},

	// device
	"level":  {typ: "INTEGER", desc: "Volume 0-100, 0 mutes (for volume)."},
	"r":      {typ: "NUMBER", desc: "Red 0-255 (for led)."},
	"g":      {typ: "NUMBER", desc: "Green 0-255 (for led)."},
	"b":      {typ: "NUMBER", desc: "Blue 0-255 (for led)."},
	"device": {typ: "STRING", desc: "Speaker name as the user said it (for bluetooth_connect, optional for bluetooth_disconnect)."},

	// schedule
	"hour":           {typ: "INTEGER", desc: "Hour 0-23 (for alarm, reminder)."},
	"minute":         {typ: "INTEGER", desc: "Minute 0-59 (for alarm, reminder)."},
	"days":           {typ: "STRING", desc: "Repeat days: 'once' (default), 'daily', 'weekdays', 'weekends', or day names like 'mon, wed, fri' (for alarm, reminder)."},
	"day":            {typ: "STRING", desc: "One-time date: 'today', 'tomorrow', a day name, or YYYY-MM-DD (for alarm, reminder)."},
	"label":          {typ: "STRING", desc: "Optional name, e.g. 'gym' or 'pasta' (for alarm, timer)."},
	"tone":           {typ: "STRING", desc: "Alarm tone: 'classic', 'chime', 'digital', 'rising', uploaded file, or downloaded song (for alarm)."},
	"enabled":        {typ: "BOOLEAN", desc: "False to create/keep alarm off; default true (for alarm)."},
	"type":           {typ: "STRING", desc: "'alarm' (default) or 'briefing' (for alarm).", enum: []string{"alarm", "briefing"}},
	"briefing_start": {typ: "STRING", desc: "'after_stop' (default) or 'automatic' (for briefing alarm).", enum: []string{"after_stop", "automatic"}},
	"seconds":        {typ: "INTEGER", desc: "Countdown duration in seconds, max 86400 (for timer)."},
	"text":           {typ: "STRING", desc: "Reminder or action instruction, e.g. 'Remind the user to call the bank' (for reminder)."},
	"in_minutes":     {typ: "INTEGER", desc: "Minutes from now instead of hour/minute (for reminder)."},
	"kind":           {typ: "STRING", desc: "For reminder: 'reminder' (default) or 'action'. For cancel: 'alarm' or 'reminder'."},
	"id":             {typ: "INTEGER", desc: "Item id from list (for cancel)."},
}

var groupedGroups = []groupedGroupDef{
	{
		name:    groupedMusicTool,
		summary: "Controls music playback, queue, output speaker, and settings.",
		actions: []groupedActionDef{
			{
				action:   "play",
				realTool: "play",
				hubOwned: func(a toolAvail) bool { return a.musicTools },
				descLine: "- play: play a song now or next (query; optional when: 'now'|'next').",
				required: []string{"query"},
				args:     []string{"query", "when"},
				validate: validateEnum("when", "now", "next"),
			},
			{
				action:    "pause",
				realTool:  "playback",
				hubOwned:  func(a toolAvail) bool { return a.musicTools },
				descLine:  "- pause: pause playback.",
				fixedArgs: map[string]any{"action": "pause"},
			},
			{
				action:    "resume",
				realTool:  "playback",
				hubOwned:  func(a toolAvail) bool { return a.musicTools },
				descLine:  "- resume: resume playback.",
				fixedArgs: map[string]any{"action": "resume"},
			},
			{
				action:    "stop",
				realTool:  "playback",
				hubOwned:  func(a toolAvail) bool { return a.musicTools },
				descLine:  "- stop: stop playback and clear the queue.",
				fixedArgs: map[string]any{"action": "stop"},
			},
			{
				action:    "next",
				realTool:  "playback",
				hubOwned:  func(a toolAvail) bool { return a.musicTools },
				descLine:  "- next: skip to the next track.",
				fixedArgs: map[string]any{"action": "next"},
			},
			{
				action:    "previous",
				realTool:  "playback",
				hubOwned:  func(a toolAvail) bool { return a.musicTools },
				descLine:  "- previous: go to the previous track.",
				fixedArgs: map[string]any{"action": "previous"},
			},
			{
				action:   "output",
				realTool: "music_output",
				hubOwned: func(a toolAvail) bool { return a.musicTools },
				descLine: "- output: move music to another speaker or list speakers (optional target).",
				args:     []string{"target"},
			},
			{
				action:   "status",
				realTool: "music_status",
				hubOwned: func(a toolAvail) bool { return a.musicTools },
				descLine: "- status: show what is playing and queued next.",
			},
			{
				action:   "settings",
				realTool: "music_settings",
				descLine: "- settings: turn autoplay or caching on/off (optional autoplay, caching: 'on'|'off').",
				args:     []string{"autoplay", "caching"},
				validate: func(raw map[string]any) string {
					if msg := validateEnum("autoplay", "on", "off")(raw); msg != "" {
						return msg
					}
					return validateEnum("caching", "on", "off")(raw)
				},
			},
		},
	},
	{
		name:    groupedDeviceTool,
		summary: "Controls device volume, LED ring, info, and Bluetooth speakers.",
		actions: []groupedActionDef{
			{
				action:   "volume",
				realTool: volumeToolName,
				hubOwned: func(a toolAvail) bool { return a.musicTools },
				descLine: "- volume: set speaker volume 0-100 (level; optional target).",
				required: []string{"level"},
				args:     []string{"level", "target"},
			},
			{
				action:   "led",
				realTool: "set_led_strip",
				descLine: "- led: set the RGB LED ring color (r, g, b: 0-255).",
				required: []string{"r", "g", "b"},
				args:     []string{"r", "g", "b"},
			},
			{
				action:   "info",
				realTool: "device_info",
				descLine: "- info: get device IP, Wi-Fi signal, uptime, firmware, free memory.",
			},
			{
				action:    "bluetooth_status",
				realTool:  bluetooth.ToolName,
				hubOwned:  func(a toolAvail) bool { return a.btTool },
				descLine:  "- bluetooth_status: check connected Bluetooth speaker and list known ones.",
				fixedArgs: map[string]any{"action": "status"},
			},
			{
				action:    "bluetooth_scan",
				realTool:  bluetooth.ToolName,
				hubOwned:  func(a toolAvail) bool { return a.btTool },
				descLine:  "- bluetooth_scan: scan ~10s for nearby Bluetooth speakers.",
				fixedArgs: map[string]any{"action": "scan"},
			},
			{
				action:    "bluetooth_connect",
				realTool:  bluetooth.ToolName,
				hubOwned:  func(a toolAvail) bool { return a.btTool },
				descLine:  "- bluetooth_connect: connect (and pair if needed) a Bluetooth speaker by name (device).",
				fixedArgs: map[string]any{"action": "connect"},
				required:  []string{"device"},
				args:      []string{"device"},
			},
			{
				action:    "bluetooth_disconnect",
				realTool:  bluetooth.ToolName,
				hubOwned:  func(a toolAvail) bool { return a.btTool },
				descLine:  "- bluetooth_disconnect: disconnect a Bluetooth speaker (optional device).",
				fixedArgs: map[string]any{"action": "disconnect"},
				args:      []string{"device"},
			},
		},
	},
	{
		name:    groupedScheduleTool,
		summary: "Manages alarms, timers, reminders, and scheduled actions.",
		actions: []groupedActionDef{
			{
				action:   "alarm",
				realTool: "set_alarm",
				descLine: "- alarm: set an alarm at hour:minute 24h (hour, minute; optional days, day, label, tone, enabled, type, briefing_start).",
				required: []string{"hour", "minute"},
				args:     []string{"hour", "minute", "days", "day", "label", "tone", "enabled", "type", "briefing_start"},
				validate: func(raw map[string]any) string {
					if msg := validateEnum("type", "alarm", "briefing")(raw); msg != "" {
						return msg
					}
					return validateEnum("briefing_start", "after_stop", "automatic")(raw)
				},
			},
			{
				action:   "timer",
				realTool: "set_timer",
				descLine: "- timer: start a countdown timer up to 24h (seconds; optional label).",
				required: []string{"seconds"},
				args:     []string{"seconds", "label"},
			},
			{
				action:   "reminder",
				realTool: "schedule",
				descLine: "- reminder: schedule a reminder or action (text; in_minutes or hour and minute; optional days, day, kind: 'reminder'|'action').",
				required: []string{"text"},
				args:     []string{"text", "hour", "minute", "days", "day", "in_minutes", "kind"},
				validate: validateEnum("kind", "reminder", "action"),
			},
			{
				action:   "list",
				realTool: "list_schedule",
				descLine: "- list: list alarms, running timers, reminders, and pending/ringing items.",
			},
			{
				action:   "cancel",
				realTool: "cancel_scheduled",
				descLine: "- cancel: delete an item by kind and id from list (kind: 'alarm'|'reminder', id).",
				required: []string{"kind", "id"},
				args:     []string{"kind", "id"},
				validate: validateEnum("kind", "alarm", "reminder"),
			},
			{
				action:    "stop_ringing",
				realTool:  "ringing_alarm",
				descLine:  "- stop_ringing: stop the currently ringing alarm or timer.",
				fixedArgs: map[string]any{"action": "stop"},
			},
			{
				action:    "snooze",
				realTool:  "ringing_alarm",
				descLine:  "- snooze: snooze the currently ringing alarm or timer.",
				fixedArgs: map[string]any{"action": "snooze"},
			},
			{
				action:   "heard",
				realTool: "acknowledge_reminders",
				descLine: "- heard: mark all pending reminders as heard.",
			},
		},
	},
}

func validateEnum(key string, allowed ...string) func(map[string]any) string {
	return func(raw map[string]any) string {
		v, ok := raw[key]
		if !ok || v == nil {
			return ""
		}
		s, ok := v.(string)
		if !ok {
			return fmt.Sprintf("%s must be a string", key)
		}
		for _, a := range allowed {
			if s == a {
				return ""
			}
		}
		return fmt.Sprintf("%s must be one of: %s", key, strings.Join(allowed, ", "))
	}
}

func isGroupedTool(name string) bool {
	return name == groupedMusicTool || name == groupedDeviceTool || name == groupedScheduleTool
}

func (act groupedActionDef) available(a toolAvail) bool {
	if act.hubOwned != nil && act.hubOwned(a) {
		return true
	}
	return a.boardTools[act.realTool]
}

// groupedToolDeclarations builds the Gemini declarations for all groups that
// have at least one available action, and returns the set of underlying tool
// names covered by those declarations.
func groupedToolDeclarations(avail toolAvail) ([]map[string]any, map[string]bool) {
	var decls []map[string]any
	covered := map[string]bool{}

	for _, g := range groupedGroups {
		var actions []string
		var lines []string
		usedProps := map[string]bool{}
		hasReminder, hasCancel := false, false

		for _, act := range g.actions {
			if !act.available(avail) {
				continue
			}
			covered[act.realTool] = true
			actions = append(actions, act.action)
			lines = append(lines, act.descLine)
			for _, k := range act.args {
				if k == "target" && g.name == groupedDeviceTool && !avail.musicTools {
					continue
				}
				usedProps[k] = true
			}
			if g.name == groupedScheduleTool {
				if act.action == "reminder" {
					hasReminder = true
				} else if act.action == "cancel" {
					hasCancel = true
				}
			}
		}
		if len(actions) == 0 {
			continue
		}

		props := map[string]any{
			"action": map[string]any{
				"type":        "STRING",
				"description": "Action to perform: " + strings.Join(actions, ", ") + ".",
				"enum":        actions,
			},
		}
		for k := range usedProps {
			spec := groupedPropSpecs[k]
			p := map[string]any{
				"type":        spec.typ,
				"description": spec.desc,
			}
			if k == "kind" {
				switch {
				case hasReminder && hasCancel:
					p["enum"] = []string{"reminder", "action", "alarm"}
				case hasReminder:
					p["enum"] = []string{"reminder", "action"}
				case hasCancel:
					p["enum"] = []string{"alarm", "reminder"}
				}
			} else if len(spec.enum) > 0 {
				p["enum"] = spec.enum
			}
			props[k] = p
		}

		decls = append(decls, map[string]any{
			"name":        g.name,
			"description": g.summary + "\n" + strings.Join(lines, "\n"),
			"parameters": map[string]any{
				"type":       "OBJECT",
				"required":   []string{"action"},
				"properties": props,
			},
		})
	}
	return decls, covered
}

type decodedCall struct {
	Tool string
	Args json.RawMessage
}

// decodeGroupedCall validates and translates a grouped tool call into the
// underlying real tool name and arguments. On error it returns a non-empty
// error message suitable for toolError without calling any tool.
func decodeGroupedCall(groupName string, args json.RawMessage, avail toolAvail) (decodedCall, string) {
	var grp *groupedGroupDef
	for i := range groupedGroups {
		if groupedGroups[i].name == groupName {
			grp = &groupedGroups[i]
			break
		}
	}
	if grp == nil {
		return decodedCall{}, fmt.Sprintf("unknown grouped tool %q", groupName)
	}

	raw := map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &raw); err != nil {
			return decodedCall{}, "arguments must be a JSON object"
		}
	}

	action, _ := raw["action"].(string)
	action = strings.TrimSpace(action)
	if action == "" {
		return decodedCall{}, "action is required"
	}

	var matched *groupedActionDef
	var availActions []string
	for i := range grp.actions {
		act := &grp.actions[i]
		if act.available(avail) {
			availActions = append(availActions, act.action)
		}
		if act.action == action {
			matched = act
		}
	}
	if matched == nil {
		if len(availActions) == 0 {
			return decodedCall{}, fmt.Sprintf("%s has no available actions", groupName)
		}
		return decodedCall{}, fmt.Sprintf("unknown %s action %q; valid actions: %s",
			groupName, action, strings.Join(availActions, ", "))
	}
	if !matched.available(avail) {
		return decodedCall{}, fmt.Sprintf("%s action %q is not available on this device", groupName, action)
	}

	var missing []string
	for _, req := range matched.required {
		if !hasRequiredArg(raw, req, groupedPropSpecs[req].typ) {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return decodedCall{}, fmt.Sprintf("%s %s requires %s", groupName, action, strings.Join(missing, ", "))
	}

	if matched.validate != nil {
		if msg := matched.validate(raw); msg != "" {
			return decodedCall{}, msg
		}
	}

	out := map[string]any{}
	for k, v := range matched.fixedArgs {
		out[k] = v
	}
	for _, k := range matched.args {
		if k == "target" && groupName == groupedDeviceTool && !avail.musicTools {
			continue
		}
		v, ok := raw[k]
		if !ok || v == nil {
			continue
		}
		out[k] = v
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return decodedCall{}, "failed to encode tool arguments"
	}
	return decodedCall{Tool: matched.realTool, Args: encoded}, ""
}

func hasRequiredArg(raw map[string]any, key, typ string) bool {
	v, ok := raw[key]
	if !ok || v == nil {
		return false
	}
	switch typ {
	case "STRING":
		s, ok := v.(string)
		return ok && strings.TrimSpace(s) != ""
	case "INTEGER", "NUMBER":
		_, ok := v.(float64)
		return ok
	case "BOOLEAN":
		_, ok := v.(bool)
		return ok
	default:
		return true
	}
}

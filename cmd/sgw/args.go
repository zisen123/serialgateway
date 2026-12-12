package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// flagOptionalValue lists value flags that may be given bare; the bare form
// stores the default. Only the --flag=value form sets a custom value, so a
// following positional is never swallowed.
var flagOptionalValue = map[string]string{"ready-marker": "READY"}

// flagTakesValue marks which flags require a value. Everything else is boolean.
var flagTakesValue = map[string]bool{
	"config":            true,
	"server":            true,
	"device":            true,
	"target":            true,
	"lines":             true,
	"silence-timeout":   true,
	"max-duration":      true,
	"user":              true,
	"log":               true,
	"duration":          true,
	"expect":            true,
	"known-hosts":       true,
	"expected-host-key": true,
	"password-env":      true,
	"ready-marker":      true,
	"timeout":           true,
	"file":              true,
	"data":              true,
	"baudrate":          true,
	"temporary":         false,
	"yes":               false,
	"show-buffer":       false,
	"escapes":           false,
	"newline":           false,
	"send-spaces":       false,
	"json":              false,
	"help":              false,
}

type parsedArgs struct {
	flagValues  map[string][]string
	boolFlags   map[string]bool
	positionals []string
	dd          []string
	sawDD       bool
}

func (p *parsedArgs) bool(name string) bool { return p.boolFlags[name] }

func (p *parsedArgs) flag(name string) string {
	values := p.flagValues[name]
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

func (p *parsedArgs) flags(name string) []string { return p.flagValues[name] }

func parseArgs(argv []string) (*parsedArgs, *CLIError) {
	p := &parsedArgs{flagValues: map[string][]string{}, boolFlags: map[string]bool{}}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			p.sawDD = true
			p.dd = append(p.dd, argv[i+1:]...)
			break
		}
		if arg == "-h" || arg == "--help" {
			p.boolFlags["help"] = true
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name := arg[2:]
			value := ""
			hasValue := false
			if idx := strings.IndexByte(name, '='); idx >= 0 {
				value = name[idx+1:]
				name = name[:idx]
				hasValue = true
			}
			takesValue, known := flagTakesValue[name]
			if !known {
				return nil, usageError(fmt.Sprintf("未知参数 --%s", name), "运行 sgw help 查看用法")
			}
			if !takesValue {
				if hasValue {
					parsed, err := strconv.ParseBool(value)
					if err != nil {
						return nil, usageError(fmt.Sprintf("参数 --%s 需要布尔值", name), "")
					}
					p.boolFlags[name] = parsed
				} else {
					p.boolFlags[name] = true
				}
				continue
			}
			if fallback, optional := flagOptionalValue[name]; optional && !hasValue {
				value, hasValue = fallback, true
			}
			if !hasValue {
				if i+1 >= len(argv) {
					return nil, usageError(fmt.Sprintf("参数 --%s 需要值", name), "")
				}
				i++
				value = argv[i]
			}
			p.flagValues[name] = append(p.flagValues[name], value)
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			return nil, usageError(fmt.Sprintf("未知参数 %s", arg), "如需把参数透传给远端命令或 ssh，请放在 -- 之后")
		}
		p.positionals = append(p.positionals, arg)
	}
	return p, nil
}

func hasJSONFlag(argv []string) bool {
	for _, arg := range argv {
		if arg == "--" {
			break
		}
		if arg == "--json" {
			return true
		}
		if strings.HasPrefix(arg, "--json=") {
			if parsed, err := strconv.ParseBool(strings.TrimPrefix(arg, "--json=")); err == nil {
				return parsed
			}
		}
	}
	return false
}

func (d *driver) floatFlag(name string) (float64, *CLIError) {
	raw := d.flag(name)
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 {
		return 0, usageError(fmt.Sprintf("--%s 必须是大于 0 的秒数", name), "")
	}
	return value, nil
}

func (d *driver) intFlag(name string, fallback int) (int, *CLIError) {
	raw := d.flag(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, usageError(fmt.Sprintf("--%s 必须是大于 0 的整数", name), "")
	}
	return value, nil
}

func (d *driver) httpTimeout() time.Duration {
	raw := d.flag("timeout")
	if raw == "" {
		return 30 * time.Second
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 {
		return 30 * time.Second
	}
	return time.Duration(value * float64(time.Second))
}

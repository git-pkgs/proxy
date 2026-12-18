package cli

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/git-pkgs/proxy/internal/config"
)

func configDiff(active, next config.Config, reloaded bool) string {
	var out strings.Builder
	auth, rotated := active.Upstream.RotatedAuth(next.Upstream.Auth)
	active.Upstream.Auth = auth
	applied := active.Cooldown.Reload(next.Cooldown)
	policyChanged := !active.Cooldown.SamePolicy(applied)
	if reloaded {
		if policyChanged {
			out.WriteString("Reloaded cooldown policies.\n")
		}
		out.WriteString("Reloaded denylist and cooldown exemptions.\n")
		if rotated {
			out.WriteString("Rotated upstream credentials.\n")
		}
	} else {
		if rotated {
			out.WriteString("Reloadable:\n  upstream.auth: credentials changed\n")
		}
		if policyChanged {
			if out.Len() == 0 {
				out.WriteString("Reloadable:\n")
			}
			out.WriteString("  cooldown: policies changed\n")
		}
		listChange(&out, "denylist.packages", active.Denylist.Packages, next.Denylist.Packages)
		listChange(&out, "cooldown.exempt", active.Cooldown.Exempt, next.Cooldown.Exempt)
	}
	active.Denylist.Packages = next.Denylist.Packages
	active.Cooldown = applied
	var restart []string
	restartFields(reflect.ValueOf(active), reflect.ValueOf(next), "", &restart)
	if len(restart) > 0 {
		out.WriteString("Restart required:\n")
		for _, field := range restart {
			fmt.Fprintf(&out, "  %s\n", field)
		}
	}
	if out.Len() == 0 {
		return "No configuration changes.\n"
	}
	return out.String()
}

func listChange(out *strings.Builder, field string, before, after []config.DenylistEntry) {
	if slices.Equal(before, after) {
		return
	}
	if out.Len() == 0 {
		out.WriteString("Reloadable:\n")
	}
	if len(before) == len(after) {
		fmt.Fprintf(out, "  %s: entries changed\n", field)
	} else {
		fmt.Fprintf(out, "  %s: %d -> %d\n", field, len(before), len(after))
	}
}

// Report map fields as a whole: their keys can contain credentials.
func restartFields(before, after reflect.Value, prefix string, changes *[]string) {
	for field := range before.Type().Fields() {
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		a, b := before.FieldByIndex(field.Index), after.FieldByIndex(field.Index)
		if (a.Kind() == reflect.Map || a.Kind() == reflect.Slice) && a.Len() == 0 && b.Len() == 0 {
			continue
		}
		if field.Type.Kind() == reflect.Struct {
			restartFields(a, b, prefix+name+".", changes)
		} else if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			line := prefix + name
			if line == "listen" {
				line += fmt.Sprintf(": %q -> %q", a.String(), b.String())
			}
			*changes = append(*changes, line)
		}
	}
}

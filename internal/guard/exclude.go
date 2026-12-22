// SPDX-License-Identifier: GPL-3.0-or-later

package guard

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// Exclusions is what the admin keeps the guard from killing. It comes from the flags only, so that a
// workload cannot exclude itself.
type Exclusions struct {
	// cgroups are globs of cgroup paths, pods are globs of namespace/name.
	cgroups, pods []string
}

// Add adds one pattern, a glob of a cgroup path when it starts with "/" and of a pod as namespace/name
// otherwise. A "*" does not match "/", and a "\" in a cgroup path is a literal character.
func (x *Exclusions) Add(pattern string) error {
	cgroupPath := strings.HasPrefix(pattern, "/")
	glob := pattern
	if cgroupPath {
		glob = literal(pattern)
	}
	// Match checks the syntax of the whole pattern, whether the name matches or not.
	if _, err := path.Match(glob, ""); err != nil {
		return err
	}
	if cgroupPath {
		if path.Clean(pattern) != pattern {
			return fmt.Errorf("no cgroup path is matched, did you mean %q", path.Clean(pattern))
		}
		x.cgroups = append(x.cgroups, pattern)
		return nil
	}
	namespace, name, _ := strings.Cut(pattern, "/")
	// A namespace has no ".", while a cgroup such as system.slice does.
	if strings.Contains(namespace, ".") && name != "" {
		return fmt.Errorf("a namespace has no \".\", a cgroup path starts with /: did you mean %q", "/"+pattern)
	}
	if namespace == "" || name == "" || strings.Contains(name, "/") {
		return errors.New("neither a cgroup path, which starts with /, nor namespace/name of a pod")
	}
	x.pods = append(x.pods, pattern)
	return nil
}

// String lists the patterns.
func (x Exclusions) String() string {
	return strings.Join(append(append([]string{}, x.cgroups...), x.pods...), " ")
}

// literal keeps a "\" of a cgroup path, as in the systemd escape \x2d, from escaping the character behind it.
func literal(glob string) string {
	return strings.ReplaceAll(glob, `\`, `\\`)
}

// cgroup returns the pattern that matches the cgroup or one of its parents.
func (x Exclusions) cgroup(rel string) (string, bool) {
	for p := rel; ; p = path.Dir(p) {
		for _, pattern := range x.cgroups {
			if ok, _ := path.Match(literal(pattern), p); ok {
				return pattern, true
			}
		}
		if p == path.Dir(p) {
			return "", false
		}
	}
}

// pod returns the pattern that matches the pod. Add has checked the syntax of all patterns.
func (x Exclusions) pod(namespace, name string) (string, bool) {
	for _, pattern := range x.pods {
		if ok, _ := path.Match(pattern, namespace+"/"+name); ok {
			return pattern, true
		}
	}
	return "", false
}

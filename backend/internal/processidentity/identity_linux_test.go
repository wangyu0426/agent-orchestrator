//go:build linux

package processidentity

import "testing"

func TestParseBootTime(t *testing.T) {
	boot, err := parseBootTime([]byte("cpu 1 2\nbtime 1798198940\nprocesses 3\n"))
	if err != nil || boot.Unix() != 1798198940 {
		t.Fatalf("parseBootTime = %v, %v", boot, err)
	}
	for _, stat := range []string{"", "cpu 1 2\n", "btime x\n", "btime 0\n"} {
		if _, err := parseBootTime([]byte(stat)); err == nil {
			t.Fatalf("parseBootTime(%q) succeeded", stat)
		}
	}
}

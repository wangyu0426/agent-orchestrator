package config

import "testing"

func TestLoadCapacity(t *testing.T) {
	t.Setenv("AO_MAX_WORKERS", "4")
	t.Setenv("AO_MAX_REVIEWERS", "2")
	t.Setenv("AO_MAX_WORKERS_PER_PROJECT", "3")
	t.Setenv("AO_PROJECT_WORKER_CAPS", "a=1, b=0")
	t.Setenv("AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB", "1024")
	l, err := loadCapacity()
	if err != nil {
		t.Fatal(err)
	}
	if l.Workers != 4 || l.Reviewers != 2 || l.ProjectWorkers != 3 || l.ProjectOverrides["a"] != 1 || l.ProjectOverrides["b"] != 0 || l.MemoryPauseBytes != 1<<30 {
		t.Fatalf("%+v", l)
	}
	if _, ok := l.ProjectOverrides["b"]; !ok {
		t.Fatal("explicit zero override must be kept")
	}
}

func TestLoadCapacityRejectsBadValues(t *testing.T) {
	for name, val := range map[string]string{
		"AO_MAX_WORKERS": "-1", "AO_MAX_REVIEWERS": "x", "AO_PROJECT_WORKER_CAPS": "a", "AO_ADMISSION_RESUME_AVAILABLE_MEMORY_MB": "10",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, val)
			t.Setenv("AO_ADMISSION_MIN_AVAILABLE_MEMORY_MB", "100")
			if _, err := loadCapacity(); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestLoadCapacityDefaultsUnlimited(t *testing.T) {
	l, err := loadCapacity()
	if err != nil || l.Enabled() {
		t.Fatalf("%+v %v", l, err)
	}
}

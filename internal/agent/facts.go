package agent

import "time"

// Facts is what Ersava learns about this server: its system, its size, Docker, and which
// ports are taken by which program. No file contents, no values, no names of users.
type Facts struct {
	Hostname    string     `json:"hostname"`
	OS          string     `json:"os"`
	OSVersion   string     `json:"os_version"`
	OSName      string     `json:"os_name"`
	Arch        string     `json:"arch"`
	CPUs        int        `json:"cpus"`
	MemoryMB    int        `json:"memory_mb"`
	DiskTotalGB float64    `json:"disk_total_gb"`
	DiskFreeGB  float64    `json:"disk_free_gb"`
	Docker      string     `json:"docker"`
	Compose     string     `json:"compose"`
	Listeners   []Listener `json:"listeners"`
	Can         []string   `json:"can"` // what this agent knows beyond the first plans
	// where copies of backups go, without any key; empty: nowhere
	Copies  string       `json:"copies"`
	Backups []BackupNews `json:"backups"`
}

// BackupNews is how the backups of one environment are doing.
type BackupNews struct {
	App          string     `json:"app"`
	Days         int        `json:"days"` // 0: no daily backup is wanted
	SavedAt      *time.Time `json:"saved_at"`
	CopiedAt     *time.Time `json:"copied_at"`
	CopyProblem  string     `json:"copy_problem"`
	CheckedAt    *time.Time `json:"checked_at"` // last put into an empty database, and it worked
	Tables       int        `json:"tables"`
	CheckProblem string     `json:"check_problem"`
	// the files of the application, where somebody wants them copied as well
	Files        int        `json:"files"`
	FilesAt      *time.Time `json:"files_at"`
	FilesProblem string     `json:"files_problem"`
}

type Listener struct {
	Port    int    `json:"port"`
	Process string `json:"process"`
}

func limit(text string, most int) string { return text[:min(len(text), most)] }

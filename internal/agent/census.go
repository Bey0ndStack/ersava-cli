package agent

// Census is what runs on this server besides, or without, Ersava: read, never changed. It is
// looked at only when somebody switched that on for this server, and it holds names and never
// values: no environment variable's content, no argument of a program, no line of a
// configuration (ADR-126).
type Census struct {
	Containers []FoundContainer `json:"containers"`
	Units      []FoundUnit      `json:"units"`
	Processes  []FoundProcess   `json:"processes"` // programs that listen outside of a container
	Kept       []FoundKept      `json:"kept"`      // kept running by pm2
	Sites      []FoundSite      `json:"sites"`
	Folders    []FoundFolder    `json:"folders"`
	Timers     []FoundTimer     `json:"timers"`
	// what could not be looked at, in words
	Blind []string `json:"blind"`
}

// FoundContainer is one container of Docker.
type FoundContainer struct {
	ID       string       `json:"id"`
	Name     string       `json:"name"`
	Image    string       `json:"image"`
	ImageID  string       `json:"image_id"`
	State    string       `json:"state"`
	Health   string       `json:"health"`
	Restarts int          `json:"restarts"`
	Started  string       `json:"started"`
	Project  string       `json:"project"` // of Docker Compose
	Service  string       `json:"service"`
	Folder   string       `json:"folder"`  // where its Compose file is
	Manager  string       `json:"manager"` // ersava, coolify, dokploy, …; empty: nobody we know
	App      string       `json:"app"`     // the environment of Ersava it belongs to
	Ports    []FoundPort  `json:"ports"`
	Networks []string     `json:"networks"`
	Mounts   []FoundMount `json:"mounts"`
	Names    []string     `json:"env_names"`
}

// FoundPort says which port of the server leads into a container.
type FoundPort struct {
	Inside  int  `json:"inside"`
	Outside int  `json:"outside"` // 0: not published
	Public  bool `json:"public"`  // not only for this server itself
}

// FoundMount is a place whose files outlive the container.
type FoundMount struct {
	Kind string `json:"kind"` // volume or bind
	From string `json:"from"`
	To   string `json:"to"`
}

// FoundUnit is a service of systemd that did not come with the system.
type FoundUnit struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Program string `json:"program"` // without its arguments
	Folder  string `json:"folder"`
	User    string `json:"user"`
}

// FoundProcess is a program that listens on a port.
type FoundProcess struct {
	Port   int    `json:"port"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
	Unit   string `json:"unit"`
}

// FoundKept is a program that pm2 keeps running.
type FoundKept struct {
	Name   string `json:"name"`
	Script string `json:"script"`
	Folder string `json:"folder"`
	Copies int    `json:"copies"`
}

// FoundSite is one address that a web server on this machine answers for.
type FoundSite struct {
	Server string   `json:"server"` // nginx, caddy, apache
	File   string   `json:"file"`
	Names  []string `json:"names"`
	TLS    bool     `json:"tls"`
	To     []string `json:"to"`     // host:port or a socket
	Folder string   `json:"folder"` // files it serves itself
}

// FoundFolder is a working copy of a repository.
type FoundFolder struct {
	Path   string `json:"path"`
	Remote string `json:"remote"` // without a name or password in it
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

// FoundTimer is something that runs by the clock.
type FoundTimer struct {
	File     string `json:"file"`
	Schedule string `json:"schedule"`
	Program  string `json:"program"` // without its arguments
}

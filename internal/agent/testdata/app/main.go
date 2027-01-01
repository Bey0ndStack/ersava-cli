// The application the agent's tests deploy: it says which version it is, what it was given and
// whether it reaches its database and its cache.
package main

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	if os.Getenv("CRASH") != "" {
		log.Println("it crashed on purpose")
		os.Exit(3)
	}
	if os.Getenv("FICKLE") != "" { // it answers, and ends after a while
		time.AfterFunc(8*time.Second, func() { log.Fatal("it does not stay") })
	}
	if os.Getenv("HUNGRY") != "" {
		log.Println("it takes all the memory there is")
		var all [][]byte
		for {
			part := make([]byte, 8<<20)
			for i := range part {
				part[i] = 1
			}
			all = append(all, part)
			time.Sleep(time.Duration(len(all)) * time.Millisecond)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "work" {
		for { // a worker
			time.Sleep(time.Hour)
		}
	}
	say := func(path string, answer func(*http.Request) string) {
		http.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, answer(r)) })
	}
	say("/health", func(*http.Request) string { return "ok" })
	say("/who", func(*http.Request) string {
		time.Sleep(50 * time.Millisecond) // so that visitors who come together are here together
		name, _ := os.Hostname()
		return name
	})
	say("/version", func(*http.Request) string { return os.Getenv("VERSION") })
	say("/env/{name}", func(r *http.Request) string { return os.Getenv(r.PathValue("name")) })
	say("/path/", func(r *http.Request) string { return r.URL.Path })
	say("/old/path/", func(r *http.Request) string { return r.URL.Path })
	say("/say/{text}", func(r *http.Request) string {
		fmt.Println("out", r.PathValue("text"))
		fmt.Fprintln(os.Stderr, "err", r.PathValue("text"))
		return "said"
	})
	say("/keep", func(*http.Request) string { // a file in a folder that outlives the container
		if err := os.WriteFile("/uploads/kept", []byte("yes"), 0o600); err != nil {
			return err.Error()
		}
		return "kept"
	})
	http.HandleFunc("/fail", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "broken", 500) })
	say("/cache", func(*http.Request) string { return ask(hostOf("REDIS_URL"), "PING\r\n") })
	say("/database", func(*http.Request) string {
		c, err := net.DialTimeout("tcp", hostOf("DATABASE_URL"), 3*time.Second)
		if err != nil {
			return err.Error()
		}
		c.Close()
		return "reachable"
	})
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}

func hostOf(name string) string {
	u, err := url.Parse(os.Getenv(name))
	if err != nil {
		return ""
	}
	return u.Host
}

func ask(address, question string) string {
	c, err := net.DialTimeout("tcp", address, 3*time.Second)
	if err != nil {
		return err.Error()
	}
	defer c.Close()
	fmt.Fprint(c, question)
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimPrefix(strings.TrimSpace(line), "+")
}

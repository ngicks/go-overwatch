// spike/getdents — M0 throwaway: verify chunked getdents64 d_off cookie resume semantics.
//
// Tests on btrfs (/home/watage/gitrepo, /dev/loop0). ext4/XFS/ZFS results pending real-host.
//
//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// scratchDir places the test directory; override with SPIKE_SCRATCH to target
// a specific filesystem (e.g. a loopback-mounted ext4/XFS or a ZFS dataset).
var scratchDir = func() string {
	if v := os.Getenv("SPIKE_SCRATCH"); v != "" {
		return v
	}
	return "/home/watage/gitrepo/.spike-scratch-getdents"
}()

const (
	totalFiles    = 300_000
	bufSize       = 1 << 20 // 1 MiB getdents buffer
	resumeAtPct   = 40      // pause enumeration after this percentage
	mutationN     = 1_000   // files to delete+create in mutation test
	createWorkers = 64
	removeWorkers = 64
)

// linux_dirent64 field offsets (matches kernel ABI, little-endian x86-64):
//
//	u64  d_ino       @ 0
//	i64  d_off       @ 8
//	u16  d_reclen    @ 16
//	u8   d_type      @ 18
//	char d_name[]    @ 19  (null-terminated, padded to 8-byte boundary)
func parseDirents(buf []byte) []entry {
	var entries []entry
	for len(buf) > 0 {
		if len(buf) < 19 {
			break
		}
		reclen := *(*uint16)(unsafe.Pointer(&buf[16]))
		if reclen == 0 || int(reclen) > len(buf) {
			break
		}
		doff := *(*int64)(unsafe.Pointer(&buf[8]))
		// name: bytes 19..(reclen-1), null-terminated
		nameBytes := buf[19:reclen]
		var name string
		for i, b := range nameBytes {
			if b == 0 {
				name = string(nameBytes[:i])
				break
			}
		}
		if name != "" && name != "." && name != ".." {
			entries = append(entries, entry{name: name, doff: doff})
		}
		buf = buf[reclen:]
	}
	return entries
}

type entry struct {
	name string
	doff int64
}

// getdentsAll enumerates the directory at dirfd from its current position,
// returning all entries. Caller is responsible for seeking before calling.
func getdentsAll(dirfd int) ([]entry, error) {
	buf := make([]byte, bufSize)
	var all []entry
	for {
		n, err := unix.Getdents(dirfd, buf)
		if err != nil {
			return nil, fmt.Errorf("getdents: %w", err)
		}
		if n == 0 {
			break
		}
		all = append(all, parseDirents(buf[:n])...)
	}
	return all, nil
}

// openDir opens a directory O_RDONLY|O_DIRECTORY.
func openDir(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", path, err)
	}
	return fd, nil
}

// measureRSS returns current RSS in bytes from /proc/self/status.
func measureRSS() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	var kb uint64
	for _, line := range splitLines(data) {
		if len(line) > 6 && string(line[:6]) == "VmRSS:" {
			fmt.Sscanf(string(line[6:]), "%d", &kb)
			break
		}
	}
	return kb * 1024
}

func splitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	return lines
}

func main() {
	fmt.Println("=== M0 getdents64 d_off cookie spike (btrfs) ===")
	fmt.Printf("scratch dir : %s\n", scratchDir)
	fmt.Printf("files       : %d\n", totalFiles)
	fmt.Printf("getdents buf: %d KiB\n", bufSize/1024)
	fmt.Println()

	// --- STEP 1: Create scratch directory and populate ---
	createScratch()

	// --- STEP 2: Full enumeration + throughput ---
	allNames := fullEnum()

	// --- STEP 3: Resume test ---
	resumeTest(allNames)

	// --- STEP 4: Mutation test ---
	mutationTest(allNames)

	// --- STEP 5: Cleanup ---
	cleanScratch()

	fmt.Println("\n=== spike complete ===")
}

// ---------- creation ----------

func fileName(i int) string { return fmt.Sprintf("f%06d", i) }

func createScratch() {
	fmt.Println("--- [1] Creating scratch directory ---")

	// Remove if leftover
	_ = os.RemoveAll(scratchDir)
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		panic(err)
	}

	start := time.Now()
	var created atomic.Int64

	// Fan out file creation across workers with channel-based batching.
	jobs := make(chan int, createWorkers*4)
	var wg sync.WaitGroup
	for range createWorkers {
		wg.Go(func() {
			for i := range jobs {
				p := filepath.Join(scratchDir, fileName(i))
				f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL, 0o644)
				if err != nil {
					panic(err)
				}
				f.Close()
				created.Add(1)
			}
		})
	}
	for i := range totalFiles {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	elapsed := time.Since(start)
	fmt.Printf("created %d files in %s (%.0f files/s)\n",
		created.Load(), elapsed.Round(time.Millisecond),
		float64(created.Load())/elapsed.Seconds())
	fmt.Println()
}

// ---------- full enumeration ----------

func fullEnum() map[string]struct{} {
	fmt.Println("--- [2] Full enumeration (throughput + memory) ---")

	rssBefore := measureRSS()
	runtime.GC()

	fd, err := openDir(scratchDir)
	if err != nil {
		panic(err)
	}
	defer unix.Close(fd)

	buf := make([]byte, bufSize)
	var count int
	var lastDoff int64
	start := time.Now()
	names := make(map[string]struct{}, totalFiles)

	for {
		n, err := unix.Getdents(fd, buf)
		if err != nil {
			panic(fmt.Errorf("getdents: %w", err))
		}
		if n == 0 {
			break
		}
		batch := parseDirents(buf[:n])
		for _, e := range batch {
			names[e.name] = struct{}{}
			lastDoff = e.doff
			count++
		}
	}

	elapsed := time.Since(start)
	rssAfter := measureRSS()

	fmt.Printf("entries seen   : %d\n", count)
	fmt.Printf("unique names   : %d\n", len(names))
	fmt.Printf("last d_off     : %d (0x%x)\n", lastDoff, lastDoff)
	fmt.Printf("elapsed        : %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("throughput     : %.0f entries/sec\n", float64(count)/elapsed.Seconds())
	fmt.Printf("RSS before     : %.1f MiB\n", float64(rssBefore)/(1<<20))
	fmt.Printf("RSS after      : %.1f MiB\n", float64(rssAfter)/(1<<20))
	fmt.Printf("RSS delta      : %.1f MiB\n", float64(rssAfter-rssBefore)/(1<<20))
	fmt.Println()

	if count != totalFiles {
		fmt.Printf("WARN: got %d entries, expected %d\n", count, totalFiles)
	}

	return names
}

// ---------- resume test ----------

func resumeTest(fullSet map[string]struct{}) {
	fmt.Println("--- [3] Resume test (close + reopen + seek to d_off cookie) ---")

	// Pass 1: enumerate first ~40% of entries.
	pauseAt := totalFiles * resumeAtPct / 100
	fmt.Printf("pause target   : ~%d entries (%d%%)\n", pauseAt, resumeAtPct)

	pass1Names, cookie := enumFirstN(pauseAt)
	fmt.Printf("pass1 entries  : %d\n", len(pass1Names))
	fmt.Printf("resume cookie  : %d (0x%x)\n", cookie, cookie)

	// Pass 2: reopen, seek to cookie, enumerate rest.
	pass2Names := enumFromCookie(cookie)
	fmt.Printf("pass2 entries  : %d\n", len(pass2Names))

	// Verify
	union := make(map[string]struct{}, len(pass1Names)+len(pass2Names))
	for k := range pass1Names {
		union[k] = struct{}{}
	}
	duplicates := 0
	for k := range pass2Names {
		if _, exists := union[k]; exists {
			duplicates++
		}
		union[k] = struct{}{}
	}

	missing := 0
	for k := range fullSet {
		if _, ok := union[k]; !ok {
			missing++
		}
	}
	extra := len(union) - len(fullSet)

	fmt.Printf("union size     : %d\n", len(union))
	fmt.Printf("duplicates     : %d\n", duplicates)
	fmt.Printf("missing        : %d\n", missing)
	fmt.Printf("extra          : %d\n", extra)

	if duplicates == 0 && missing == 0 && extra == 0 {
		fmt.Println("RESULT: PASS — cookie resume gives exactly-once coverage")
	} else {
		fmt.Printf("RESULT: FAIL — duplicates=%d missing=%d extra=%d\n", duplicates, missing, extra)
	}
	fmt.Println()
}

// enumFirstN enumerates up to ~n entries, returns (names, last d_off cookie).
func enumFirstN(n int) (map[string]struct{}, int64) {
	fd, err := openDir(scratchDir)
	if err != nil {
		panic(err)
	}
	defer unix.Close(fd)

	buf := make([]byte, bufSize)
	names := make(map[string]struct{})
	var lastCookie int64

	for len(names) < n {
		got, err := unix.Getdents(fd, buf)
		if err != nil {
			panic(err)
		}
		if got == 0 {
			break
		}
		batch := parseDirents(buf[:got])
		for _, e := range batch {
			names[e.name] = struct{}{}
			lastCookie = e.doff
		}
	}
	return names, lastCookie
}

// enumFromCookie opens the directory, seeks to cookie, enumerates remainder.
func enumFromCookie(cookie int64) map[string]struct{} {
	fd, err := openDir(scratchDir)
	if err != nil {
		panic(err)
	}
	defer unix.Close(fd)

	// Seek using the d_off cookie as SEEK_SET position (lseek on dir fd).
	if _, err := unix.Seek(fd, cookie, unix.SEEK_SET); err != nil {
		panic(fmt.Errorf("seek to cookie %d: %w", cookie, err))
	}

	entries, err := getdentsAll(fd)
	if err != nil {
		panic(err)
	}
	names := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		names[e.name] = struct{}{}
	}
	return names
}

// ---------- mutation test ----------

func mutationTest(fullSet map[string]struct{}) {
	fmt.Println("--- [4] Mutation test (delete+create while fd closed, then resume) ---")

	pauseAt := totalFiles * resumeAtPct / 100

	// Pass 1: enumerate ~40%, record which names we saw and the cookie.
	pass1Names, cookie := enumFirstN(pauseAt)
	fmt.Printf("pass1 entries  : %d  cookie=0x%x\n", len(pass1Names), cookie)

	// While fd is closed: delete mutationN files from the already-enumerated
	// portion, and create mutationN new files.
	var deletedNames []string
	i := 0
	for name := range pass1Names {
		if i >= mutationN {
			break
		}
		deletedNames = append(deletedNames, name)
		i++
	}

	// Choose new file names that don't collide.
	newBase := totalFiles + 1_000_000 // offset to avoid any name collision
	newNames := make([]string, mutationN)
	for j := range mutationN {
		newNames[j] = fmt.Sprintf("f%06d", newBase+j)
	}

	// Delete
	var delWg sync.WaitGroup
	delJobs := make(chan string, removeWorkers*4)
	for range removeWorkers {
		delWg.Go(func() {
			for name := range delJobs {
				_ = os.Remove(filepath.Join(scratchDir, name))
			}
		})
	}
	for _, n := range deletedNames {
		delJobs <- n
	}
	close(delJobs)
	delWg.Wait()

	// Create new files
	var crWg sync.WaitGroup
	crJobs := make(chan string, createWorkers*4)
	for range createWorkers {
		crWg.Go(func() {
			for name := range crJobs {
				p := filepath.Join(scratchDir, name)
				f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL, 0o644)
				if err != nil {
					panic(err)
				}
				f.Close()
			}
		})
	}
	for _, n := range newNames {
		crJobs <- n
	}
	close(crJobs)
	crWg.Wait()

	fmt.Printf(
		"mutations      : deleted %d, created %d new files\n",
		len(deletedNames),
		len(newNames),
	)

	// Pass 2: reopen + seek to cookie, enumerate rest.
	pass2Names := enumFromCookie(cookie)
	fmt.Printf("pass2 entries  : %d\n", len(pass2Names))

	// Untouched files = fullSet minus pass1Names minus deletedNames.
	deletedSet := make(map[string]struct{}, len(deletedNames))
	for _, n := range deletedNames {
		deletedSet[n] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(newNames))
	for _, n := range newNames {
		newSet[n] = struct{}{}
	}

	// Files that were NOT in pass1 and were NOT deleted = must appear in pass2.
	untouchedMustSee := make(map[string]struct{})
	for name := range fullSet {
		if _, inPass1 := pass1Names[name]; inPass1 {
			continue
		}
		if _, deleted := deletedSet[name]; deleted {
			continue
		}
		untouchedMustSee[name] = struct{}{}
	}

	// Check untouched coverage.
	untouchedMissed := 0
	for name := range untouchedMustSee {
		if _, ok := pass2Names[name]; !ok {
			untouchedMissed++
		}
	}

	// Check new file visibility.
	newSeen := 0
	for name := range newSet {
		if _, ok := pass2Names[name]; ok {
			newSeen++
		}
	}

	// Duplicates between pass1 and pass2.
	dupCount := 0
	for name := range pass2Names {
		if _, inPass1 := pass1Names[name]; inPass1 {
			dupCount++
		}
	}

	// Deleted files appearing in pass2 (already removed from disk).
	deletedStillSeen := 0
	for name := range deletedSet {
		if _, ok := pass2Names[name]; ok {
			deletedStillSeen++
		}
	}

	fmt.Printf("untouched must-see   : %d\n", len(untouchedMustSee))
	fmt.Printf("untouched missed     : %d\n", untouchedMissed)
	fmt.Printf("pass2 dup with pass1 : %d\n", dupCount)
	fmt.Printf("deleted still in p2  : %d\n", deletedStillSeen)
	fmt.Printf("new files seen in p2 : %d / %d\n", newSeen, mutationN)

	// Sample d_off values to characterise btrfs cookie space.
	var sampleCookies []int64
	{
		fd, _ := openDir(scratchDir)
		buf := make([]byte, bufSize)
		n, _ := unix.Getdents(fd, buf)
		unix.Close(fd)
		batch := parseDirents(buf[:n])
		limit := min(8, len(batch))
		for _, e := range batch[:limit] {
			sampleCookies = append(sampleCookies, e.doff)
		}
	}
	fmt.Printf("sample d_off values  : %v\n", sampleCookies)

	// RESULT
	if untouchedMissed == 0 {
		fmt.Println("RESULT: PASS — untouched entries exactly-once across resume boundary")
	} else {
		fmt.Printf("RESULT: FAIL — untouched missed=%d\n", untouchedMissed)
	}
	fmt.Printf("INFO: new files visible after mutation: %d/%d (POSIX-allowed to go either way)\n",
		newSeen, mutationN)
	fmt.Printf("INFO: deleted files still appearing in pass2: %d (POSIX-allowed)\n",
		deletedStillSeen)
	fmt.Println()
}

// ---------- cleanup ----------

func cleanScratch() {
	fmt.Println("--- [5] Cleanup ---")

	entries, err := os.ReadDir(scratchDir)
	if err != nil {
		fmt.Printf("readdir error (already gone?): %v\n", err)
		return
	}

	start := time.Now()
	jobs := make(chan string, removeWorkers*4)
	var wg sync.WaitGroup
	var removed atomic.Int64
	for range removeWorkers {
		wg.Go(func() {
			for name := range jobs {
				_ = os.Remove(filepath.Join(scratchDir, name))
				removed.Add(1)
			}
		})
	}
	for _, e := range entries {
		jobs <- e.Name()
	}
	close(jobs)
	wg.Wait()
	_ = os.Remove(scratchDir)

	fmt.Printf(
		"removed %d entries in %s\n",
		removed.Load(),
		time.Since(start).Round(time.Millisecond),
	)
}

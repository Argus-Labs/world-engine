// Package nondet is the fixture of the nondet analyzer.
package nondet

import (
	"bytes"
	crand "crypto/rand"
	"fmt"
	"hash/fnv"
	"hash/maphash"
	"io"
	"math/rand"
	randv2 "math/rand/v2"
	"net"
	"os"
	"runtime"
	"strings"
	"time"
	"unsafe"
)

func wallClock(deadline time.Time) time.Duration {
	now := time.Now()                 // want `time\.Now reads the wall clock`
	elapsed := time.Since(deadline)   // want `time\.Since reads the wall clock`
	left := time.Until(deadline)      // want `time\.Until reads the wall clock`
	time.Sleep(time.Millisecond)      // want `time\.Sleep reads the wall clock`
	timer := time.NewTimer(elapsed)   // want `time\.NewTimer reads the wall clock`
	ticker := time.NewTicker(elapsed) // want `time\.NewTicker reads the wall clock`
	clock := time.Now                 // want `time\.Now reads the wall clock`
	_, _, _, _ = now, timer, ticker, clock

	return left
}

// Durations, formatting and arithmetic on times that were passed in are deterministic: no
// diagnostics.
func deterministicTime(at time.Time, d time.Duration) string {
	later := at.Add(d * 2).Truncate(time.Second)

	return later.Format(time.RFC3339) + time.Duration(1500*time.Millisecond).String() + time.Unix(0, 0).UTC().String()
}

func randomness(seed uint64) int {
	a := rand.Intn(10)                 // want `rand\.Intn draws from the global random source`
	b := rand.Float64()                // want `rand\.Float64 draws from the global random source`
	c := randv2.IntN(10)               // want `rand\.IntN draws from the global random source`
	rand.Shuffle(a, func(int, int) {}) // want `rand\.Shuffle draws from the global random source`

	buf := make([]byte, 8)
	_, _ = crand.Read(buf) // want `rand\.Read draws crypto randomness`
	_ = crand.Reader       // want `rand\.Reader draws crypto randomness`

	// A generator with an explicit seed is a deterministic function of that seed.
	seeded := randv2.New(randv2.NewPCG(seed, seed))
	legacy := rand.New(rand.NewSource(int64(seed)))

	return a + int(b) + c + seeded.IntN(10) + legacy.Intn(10)
}

// Every maphash seed is random: one from MakeSeed, and the one a Hash picks on first use when it
// was given none.
func hashSeeds(key string) uint64 {
	seed := maphash.MakeSeed()                 // want `maphash\.MakeSeed makes a seed that is random in every process`
	a := maphash.String(seed, key)             // want `maphash\.String hashes with a seed that is random in every process`
	b := maphash.Comparable(maphash.Seed{}, 7) // want `maphash\.Comparable hashes with a seed that is random in every process`

	var h maphash.Hash

	h.WriteString(key)
	maphash.WriteComparable(&h, 7)

	c := h.Sum64()      // want `maphash\.Hash\.Sum64 hashes with a seed that is random in every process`
	h.SetSeed(h.Seed()) // want `maphash\.Hash\.Seed returns a seed that is random in every process`

	// A fixed hash function gives the same value in every process: no diagnostics.
	f := fnv.New64a()
	_, _ = f.Write([]byte(key))

	return a + b + c + f.Sum64()
}

func concurrency(work []int) int {
	results := make(chan int, len(work)) // want `make of a channel: channels carry values between goroutines`

	for _, w := range work {
		go func() { // want `go statement: goroutines run in an order the scheduler picks`
			results <- w * 2 // want `channel send: its timing depends on another goroutine`
		}()
	}

	total := <-results // want `channel receive: what arrives depends on another goroutine`

	select { // want `select picks among ready channels at random`
	case v := <-results: // want `channel receive: what arrives depends on another goroutine`
		total += v
	default:
	}

	close(results) // want `close of a channel: channels carry values between goroutines`

	for v := range results { // want `range over a channel: what arrives depends on another goroutine`
		total += v
	}

	return total
}

func inputOutput(r io.Reader, w io.Writer) string {
	home := os.Getenv("HOME")        // want `os\.Getenv does I/O or reads the environment`
	data, _ := os.ReadFile(home)     // want `os\.ReadFile does I/O or reads the environment`
	args := os.Args                  // want `os\.Args does I/O or reads the environment`
	_, _ = os.Stdout.Write(data)     // want `os\.Stdout does I/O or reads the environment` `os\.File\.Write does I/O or reads the environment`
	conn, _ := net.Dial("tcp", home) // want `net\.Dial does network I/O`
	all, _ := io.ReadAll(r)          // want `io\.ReadAll does I/O`
	_, _ = r.Read(data)              // want `io\.Reader\.Read does I/O`
	_, _ = w.Write(all)              // want `io\.Writer\.Write does I/O`
	fmt.Println(args)                // want `fmt\.Println does I/O on the standard streams`
	_, _ = fmt.Scanln(&home)         // want `fmt\.Scanln does I/O on the standard streams`
	_ = conn

	return home
}

// In-memory formatting and buffers are not I/O, and neither are the types, constants and error
// values of the I/O packages: no diagnostics.
func inMemory(mode os.FileMode, err error) string {
	var b strings.Builder

	b.WriteString(fmt.Sprintf("%v %d", mode, os.O_RDONLY))

	var buf bytes.Buffer
	buf.WriteString(b.String())
	fmt.Fprintf(&buf, "%v", err == io.EOF)

	return buf.String() + fmt.Sprint(mode.IsDir())
}

func machineState(p *int) uintptr {
	cores := runtime.NumCPU()             // want `runtime\.NumCPU reads scheduler or machine state`
	running := runtime.NumGoroutine()     // want `runtime\.NumGoroutine reads scheduler or machine state`
	runtime.Gosched()                     // want `runtime\.Gosched reads scheduler or machine state`
	address := uintptr(unsafe.Pointer(p)) // want `conversion of a pointer to an integer exposes an address`

	// Not a source of nondeterminism within one build.
	version := runtime.Version()
	size := unsafe.Sizeof(*p)

	return address + uintptr(cores+running+len(version)) + size
}

// The escape hatch.
func allowed() int64 {
	//cardinal:allow nondet profiling only; the value never reaches state
	start := time.Now()

	return time.Since(start).Nanoseconds() //cardinal:allow nondet profiling only; the value never reaches state
}

//cardinal:allow nondet host wiring, not simulation code
func allowedFunction() string {
	go func() {}()

	return os.Getenv("SHARD") + time.Now().String()
}

// Command sandbox runs one build action where it can't harm the machine around it: as another user,
// with no network, no view of other processes, and no files of Valkey, Buildfarm or other actions.
//
// It is setuid root, because Buildfarm's worker isn't root: the worker follows symbolic links when
// it uploads an action's outputs, so whatever the worker can read, an action can fetch. It must be
// a static binary: the action's environment is set by the client and applies to this program too,
// and LD_PRELOAD would run the client's code as root.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/tinkworks/grotz/netns"
)

const (
	workerRoot = "/data/worker"
	cacheDir   = workerRoot + "/cache"
	inside     = "inside the namespaces" // what os.Args[0] is the second time round

	// The Dockerfile makes these users.
	worker = 2002
	action = 2004

	// Seconds, the same as in buildfarm.yml.
	defaultTimeout = 600
	maximumTimeout = 3600

	prSetSeccomp      = 22
	prSetNoNewPrivs   = 38
	seccompModeFilter = 2
	oPath             = 0x200000
)

// An action's own directory: <worker root>/<instance>/executions/<id>.
var actionDir = regexp.MustCompile(`^` + workerRoot + `/[^/]+/executions/[0-9a-f-]{36}`)

func main() {
	log.SetFlags(0)
	log.SetPrefix("sandbox: ")
	if len(os.Args) < 2 {
		log.Fatal("usage: sandbox COMMAND...")
	}
	// The system call, not os.Getwd, which believes the client's $PWD.
	buffer := make([]byte, syscall.PathMax)
	n, err := syscall.Getcwd(buffer)
	if err != nil {
		log.Fatal(err)
	}
	cwd := string(buffer[:n-1])
	dir := actionDir.FindString(cwd)
	if dir == "" {
		log.Fatalf("%s is not an action's directory", cwd)
	}
	var code int
	if os.Args[0] == inside && os.Getpid() == 1 {
		code, err = runAction(dir, cwd, os.Args[1:])
	} else {
		code, err = enter(dir, cwd, os.Args[1:])
	}
	if err != nil {
		log.Fatal(err)
	}
	os.Exit(code)
}

// enter lends the directory to the action's user, runs this program again in new namespaces, and
// takes the directory back, so that the worker can read the outputs and delete the rest.
func enter(dir, cwd string, command []string) (int, error) {
	// Root changes owners below here. Every name is looked up in an open directory, so whoever
	// swaps a directory for a link can't send a change out of the worker's own files.
	root, err := os.OpenRoot(workerRoot)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if err := lend(root, dir); err != nil {
		return 0, err
	}
	child := exec.Command("/proc/self/exe")
	child.Args = append([]string{inside}, command...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNET |
			syscall.CLONE_NEWIPC | syscall.CLONE_NEWUTS,
		Credential: &syscall.Credential{Uid: 0, Gid: 0},
		Pdeathsig:  syscall.SIGKILL,
	}
	// Buildfarm sends SIGTERM to an action it gives up, and SIGKILL a second later.
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM, syscall.SIGINT)
	runtime.LockOSThread() // Pdeathsig fires when this thread ends, not the process
	if err := child.Start(); err != nil {
		return 0, err
	}
	go func() {
		select {
		case <-terminated:
		case <-time.After(limit()):
		}
		_ = child.Process.Kill() // ends every process of the action
	}()
	code, err := exitCode(child.Wait())
	if err != nil {
		return 0, err
	}
	refused, err := takeBack(root, dir, cwd)
	if refused && code == 0 {
		code = 1
	}
	return code, err
}

// limit is when to end the action. Buildfarm 2.18.1 without cgroups only reports that an action took
// too long; the process would go on for ever, on one of four cores. It allows 10 s more than the
// limit, and this a little more than that, so that its report comes first.
func limit() time.Duration {
	seconds, err := strconv.Atoi(os.Getenv("TEST_TIMEOUT")) // Bazel sets it for tests
	if err != nil || seconds <= 0 {
		seconds = defaultTimeout
	}
	return time.Duration(min(seconds, maximumTimeout)+12) * time.Second
}

// lend gives the directories below dir to the action. Input files are hard links into the cache and
// stay the worker's: an action that could change them would change the cache.
func lend(root *os.Root, dir string) error {
	return eachOwnedBy(worker, root, below(dir), func(parent *os.Root, name string, info fs.FileInfo) error {
		if !info.IsDir() {
			return nil
		}
		return parent.Lchown(name, action, action)
	})
}

// takeBack gives the worker all that the action made. An output that can't be read makes Buildfarm
// wait or try the action again for ever, so what the worker couldn't take is refused: removed, named
// on stderr, and the action fails.
func takeBack(root *os.Root, dir, cwd string) (refused bool, err error) {
	// Delete only through this one: a link that the action made can't lead out of it, to the cache
	// or to other actions.
	own, err := root.OpenRoot(below(dir))
	if err != nil {
		return false, err
	}
	defer own.Close()
	inOwn := func(path string) string { return strings.TrimPrefix(path, dir+"/") }
	// A test's temporary directory is never an output. Sockets and links are fine there.
	if scratch := os.Getenv("TEST_TMPDIR"); scratch != "" {
		if scratch = filepath.Join(cwd, scratch); scratch != dir && within(dir, scratch) {
			if err := own.RemoveAll(inOwn(scratch)); err != nil {
				refused = true // and go on: the worker needs the rest back
				log.Printf("the action fails because of TEST_TMPDIR: %v", err)
			}
		}
	}
	refuse := func(path, why string) error {
		refused = true
		log.Printf("the action fails because of %s: %s", inOwn(path), why)
		return own.Remove(inOwn(path))
	}
	links := map[string]bool{}
	err = eachOwnedBy(action, root, below(dir), func(parent *os.Root, name string, info fs.FileInfo) error {
		path := filepath.Join(parent.Name(), name)
		mode := info.Mode()
		switch {
		case mode&fs.ModeSymlink != 0:
			links[path] = true
		case !mode.IsDir() && !mode.IsRegular():
			return refuse(path, "not a file, a directory or a link")
		}
		if err := parent.Lchown(name, worker, worker); err != nil {
			return err
		}
		need := fs.FileMode(0o400)
		if mode.IsDir() {
			need = 0o700
		}
		if links[path] || mode.Perm()&need == need {
			return nil
		}
		return parent.Chmod(name, mode.Perm()|need)
	})
	if err != nil {
		return refused, err
	}
	// Only now, when everything that links lead to is readable.
	return refused, checkLinks(dir, links, refuse)
}

// checkLinks follows the action's links as the worker does when it uploads a directory, and refuses
// those that lead it in a circle or out of what it may read. Links to nothing stay: they arrive as
// links, or Bazel says that the output is missing.
func checkLinks(dir string, links map[string]bool, refuse func(path, why string) error) error {
	open := map[string]bool{} // true on the way down, false when done
	var visit func(string) error
	visit = func(path string) error {
		open[path] = true
		defer func() { open[path] = false }()
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			child := filepath.Join(path, entry.Name())
			if links[child] {
				target, err := filepath.EvalSymlinks(child)
				if err != nil || within(cacheDir, target) {
					continue
				}
				info, err := os.Stat(target)
				if err != nil {
					return err
				}
				why := ""
				const read = 4
				// access(2) asks for the real user, who is the worker here.
				if !within(dir, target) && (!info.Mode().IsRegular() || syscall.Access(target, read) != nil) {
					why = "a link out of the action's directory, to " + target
				} else if open[target] {
					why = "a link to a directory that holds it"
				}
				if why != "" {
					if err := refuse(child, why); err != nil {
						return err
					}
					continue
				}
				if !info.IsDir() {
					continue
				}
				child = target
			} else if !entry.IsDir() {
				continue
			}
			if _, seen := open[child]; !seen {
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return visit(dir)
}

// eachOwnedBy calls change for what the user owns: name in parent, and all below it. It doesn't
// follow symbolic links, and no process of the action is running when it is used.
func eachOwnedBy(uid uint32, parent *os.Root, name string, change func(*os.Root, string, fs.FileInfo) error) error {
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Uid == uid {
		if err := change(parent, name, info); err != nil {
			return err
		}
	}
	if !info.IsDir() {
		return nil
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := eachOwnedBy(uid, dir, entry.Name(), change); err != nil {
			return err
		}
	}
	return nil
}

// below is the path from the worker's root.
func below(path string) string { return strings.TrimPrefix(path, workerRoot+"/") }

func within(dir, path string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// runAction is process 1 of the new namespaces. When it ends, the kernel ends what the action left
// running.
func runAction(dir, cwd string, command []string) (int, error) {
	if err := hideFiles(dir); err != nil {
		return 0, err
	}
	if err := netns.LoopbackUp(); err != nil { // for tests that talk to themselves
		return 0, err
	}
	if err := os.Chdir(cwd); err != nil { // the same path, now in the new view
		return 0, err
	}
	// If memory runs out, the kernel should end an action and not Valkey or Buildfarm.
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0); err != nil {
		return 0, err
	}
	// Setuid programs (su, mount, this one) give the action nothing. The flag belongs to this
	// thread and what it starts.
	runtime.LockOSThread()
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return 0, os.NewSyscallError("prctl", errno)
	}
	if err := filterSockets(); err != nil {
		return 0, err
	}
	child := exec.Command(command[0], command[1:]...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: action, Gid: action},
	}
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 127, nil // as a shell does
	}
	// Process 1 inherits orphans and must collect them, or they fill the process table.
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, 0, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if pid == child.Process.Pid {
			return shellCode(status), nil
		}
	}
}

// filterSockets leaves this thread and what it starts only the sockets that namespaces and hideFiles
// cover: Unix, IPv4, IPv6 and netlink. Without it an action could open a vsock, which leads to the host
// of the virtual machine.
func filterSockets() error {
	arch := uint32(0xC000003E) // AUDIT_ARCH_X86_64
	if runtime.GOARCH == "arm64" {
		arch = 0xC00000B7 // AUDIT_ARCH_AARCH64
	}
	const (
		load    = syscall.BPF_LD | syscall.BPF_W | syscall.BPF_ABS
		equal   = syscall.BPF_JMP | syscall.BPF_JEQ | syscall.BPF_K
		atLeast = syscall.BPF_JMP | syscall.BPF_JGE | syscall.BPF_K
		ret     = syscall.BPF_RET | syscall.BPF_K

		allow = 0x7fff0000
		fail  = 0x00050000 // plus the error

		ioUringSetup = 425
	)
	// Jt and Jf are how many lines to skip. The offsets are those of struct seccomp_data: 0 the call,
	// 4 the architecture, 16 the first argument.
	filter := []syscall.SockFilter{
		{Code: load, K: 4},
		{Code: equal, K: arch, Jf: 10}, // 32-bit programs have other numbers
		{Code: load, K: 0},
		{Code: atLeast, K: 0x40000000, Jt: 8}, // x32, x86_64's other set of numbers
		{Code: equal, K: ioUringSetup, Jt: 7}, // it can open sockets too
		{Code: equal, K: syscall.SYS_SOCKET, Jf: 5},
		{Code: load, K: 16},
		{Code: equal, K: syscall.AF_UNIX, Jt: 3},
		{Code: equal, K: syscall.AF_INET, Jt: 2},
		{Code: equal, K: syscall.AF_INET6, Jt: 1},
		{Code: equal, K: syscall.AF_NETLINK, Jf: 2},
		{Code: ret, K: allow},
		{Code: ret, K: fail | uint32(syscall.ENOSYS)},
		{Code: ret, K: fail | uint32(syscall.EAFNOSUPPORT)},
	}
	program := syscall.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetSeccomp, seccompModeFilter,
		uintptr(unsafe.Pointer(&program)), 0, 0, 0)
	if errno != 0 {
		return os.NewSyscallError("seccomp", errno)
	}
	return nil
}

// hideFiles leaves /data empty but for the action's own directory and the cache, which its input
// directories are links into, and gives it its own temporary directories.
func hideFiles(dir string) error {
	mount := func(source, target, kind string, flags uintptr, data string) error {
		if err := syscall.Mount(source, target, kind, flags, data); err != nil {
			return fmt.Errorf("mount %s: %w", target, err)
		}
		return nil
	}
	if err := mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return err
	}
	const plain = syscall.MS_NOSUID | syscall.MS_NODEV
	keep := []struct {
		path  string
		flags uintptr
		fd    int
	}{{path: dir, flags: plain}, {path: cacheDir, flags: plain | syscall.MS_RDONLY}}
	for i := range keep {
		fd, err := syscall.Open(keep[i].path, oPath|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return &os.PathError{Op: "open", Path: keep[i].path, Err: err}
		}
		defer syscall.Close(fd)
		keep[i].fd = fd
	}
	// /.fly holds a socket to Fly's API, and network namespaces don't cover sockets that are files.
	for _, target := range []string{"/data", "/run", "/.fly"} {
		if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := mount("tmpfs", target, "tmpfs", plain, "mode=755,size=1m"); err != nil {
			return err
		}
	}
	for _, target := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		if err := mount("tmpfs", target, "tmpfs", plain, "mode=1777,size=1g"); err != nil {
			return err
		}
	}
	for _, k := range keep {
		if err := os.MkdirAll(k.path, 0o755); err != nil {
			return err
		}
		if err := mount(fmt.Sprintf("/proc/self/fd/%d", k.fd), k.path, "", syscall.MS_BIND, ""); err != nil {
			return err
		}
		if err := mount("", k.path, "", syscall.MS_BIND|syscall.MS_REMOUNT|k.flags, ""); err != nil {
			return err
		}
	}
	return mount("proc", "/proc", "proc", plain|syscall.MS_NOEXEC, "")
}

func exitCode(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return shellCode(exit.Sys().(syscall.WaitStatus)), nil
	}
	return 0, err
}

// shellCode turns a death by signal into 128 + signal, which is what Bazel expects.
func shellCode(status syscall.WaitStatus) int {
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

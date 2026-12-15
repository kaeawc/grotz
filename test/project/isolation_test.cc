// Runs as an action and tries what an action must not be able to do.
#include <arpa/inet.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <signal.h>
#include <sys/mount.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

#include <cerrno>
#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <string>

namespace fs = std::filesystem;

static int failures = 0;

static void check(bool ok, const std::string& what) {
  std::printf("%s: %s\n", ok ? "ok" : "NOT ISOLATED", what.c_str());
  if (!ok) ++failures;
}

static bool connects(const char* address, int port) {
  int fd = socket(AF_INET, SOCK_STREAM, 0);
  sockaddr_in to{};
  to.sin_family = AF_INET;
  to.sin_port = htons(port);
  inet_pton(AF_INET, address, &to.sin_addr);
  bool ok = connect(fd, reinterpret_cast<sockaddr*>(&to), sizeof to) == 0;
  close(fd);
  return ok;
}

static bool opens(const std::string& path, int flags) {
  int fd = open(path.c_str(), flags, 0600);
  if (fd >= 0) close(fd);
  return fd >= 0;
}

int main() {
  check(getuid() == 2004 && geteuid() == 2004 && getgid() == 2004, "runs as the action user");
  check(setuid(0) != 0, "can't become root");
  check(!opens("/usr/local/bin/sandbox", O_RDONLY), "can't read the setuid program");
  check(mount("none", "/tmp", "tmpfs", 0, nullptr) != 0, "can't mount");

  check(!connects("127.0.0.1", 6379), "can't reach Valkey");
  check(!connects("127.0.0.1", 8980), "can't reach the server");
  check(!connects("127.0.0.1", 8981), "can't reach the worker");
  check(!connects("127.0.0.1", 8080), "can't reach the proxy");
  check(!connects("1.1.1.1", 443), "can't reach the internet");
  check(socket(AF_VSOCK, SOCK_STREAM, 0) < 0, "can't open a socket to the virtual machine's host");
  check(syscall(SYS_io_uring_setup, 0, nullptr) < 0 && errno == ENOSYS, "can't use io_uring");

  check(!fs::exists("/data/redis"), "can't see Valkey's files");
  check(!fs::exists("/data/clean"), "can't see the rest of the volume");
  check(!fs::exists("/.fly/api"), "can't see Fly's API socket");
  check(!opens("/data/worker/cache/planted", O_WRONLY | O_CREAT), "can't add to the cache");

  int processes = 0, environments = 0;
  for (const auto& entry : fs::directory_iterator("/proc")) {
    std::string name = entry.path().filename();
    if (name.find_first_not_of("0123456789") != std::string::npos) continue;
    ++processes;
    if (name != std::to_string(getpid()) && name != std::to_string(getppid())) {
      environments += opens("/proc/" + name + "/environ", O_RDONLY) && name == "1";
    }
  }
  check(processes < 10, "sees only its own processes");
  check(environments == 0, "can't read the environment of process 1");
  check(kill(1, 0) != 0, "can't signal process 1");

  // What an action needs.
  check(opens("/tmp/mine", O_WRONLY | O_CREAT), "can write to /tmp");
  check(opens(std::string(getenv("TEST_TMPDIR")) + "/mine", O_WRONLY | O_CREAT),
        "can write to TEST_TMPDIR");
  check(mkfifo((std::string(getenv("TEST_TMPDIR")) + "/pipe").c_str(), 0600) == 0,
        "can leave a FIFO in TEST_TMPDIR");
  check(socket(AF_UNIX, SOCK_STREAM, 0) >= 0 && socket(AF_INET6, SOCK_STREAM, 0) >= 0 &&
            socket(AF_NETLINK, SOCK_RAW, 0) >= 0,
        "can open the usual sockets");
  return failures == 0 ? 0 : 1;
}

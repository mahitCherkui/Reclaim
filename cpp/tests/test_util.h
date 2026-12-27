#pragma once

#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#include <atomic>
#include <cerrno>
#include <chrono>
#include <cstdlib>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <functional>
#include <string>
#include <thread>

#include "jemalloc.h"

namespace reclaim::test {

class TempDir {
 public:
  TempDir() {
    char name[] = "/tmp/reclaim-test-XXXXXX";
    path_ = ::mkdtemp(name);
  }
  ~TempDir() { std::filesystem::remove_all(path_); }
  TempDir(const TempDir&) = delete;
  TempDir& operator=(const TempDir&) = delete;
  std::string File(const std::string& name) const { return path_ / name; }
  std::string str() const { return path_; }
  void Write(const std::string& name, const std::string& text) const {
    std::ofstream(File(name)) << text;
  }

 private:
  std::filesystem::path path_;
};

inline void WriteFakeCgroup(const TempDir& d) {
  d.Write("memory.current", "1000000\n");
  d.Write("memory.max", "2000000\n");
  d.Write("memory.stat",
          "anon 700000\nfile 9\nactive_anon 5\ninactive_file 4096\nactive_file 8192\nshmem "
          "12288\nkernel "
          "16384\nkernel_stack 1\nsock 512\n");
  d.Write("memory.events", "low 0\nhigh 0\nmax 3\noom 1\noom_kill 2\n");
  d.Write("memory.swap.current", "20480\n");
  d.Write("memory.pressure",
          "some avg10=12.34 avg60=1.00 avg300=0.00 total=5678\nfull avg10=0.00 avg60=0.00 "
          "avg300=0.00 total=1\n");
}

// Stands in for jemalloc, so the same tests run under sanitizers.
struct FakeJemalloc {
  static inline std::atomic<int> purges{0};
  static inline std::atomic<int> purge_result{0};
  static inline std::atomic<bool> stats_enabled{true};
  static inline std::function<void()> on_purge;  // set before asking for the purge
  static inline std::atomic<bool> epoch_refreshed{false};
  static constexpr const char* kVersion = "5.3.1-0-g81034ce1f1373e37dc865038e1bc8eeecf559ce8";
  static inline std::atomic<const char*> version{kVersion};

  static void Reset() {
    purges = 0;
    purge_result = 0;
    on_purge = nullptr;
    stats_enabled = true;
    version = kVersion;
    epoch_refreshed = false;
  }
  static int Mallctl(const char* name, void* oldp, size_t* oldlen, void* newp, size_t) {
    const std::string n = name;
    if (n == "config.stats") {
      *static_cast<bool*>(oldp) = stats_enabled;
      return 0;
    }
    if (n == "epoch") {
      epoch_refreshed = newp != nullptr;
      return 0;
    }
    if (n == "arena.4096.purge") {
      if (oldp != nullptr || oldlen != nullptr || newp != nullptr)
        return EPERM;  // As jemalloc does.
      ++purges;
      if (on_purge) on_purge();
      return purge_result;
    }
    if (n == "version") {
      *static_cast<const char**>(oldp) = version.load();
      return 0;
    }
    size_t v = 0;
    if (n == "arenas.page")
      v = 65536;
    else if (n == "stats.allocated")
      v = 100;
    else if (n == "stats.active")
      v = 200;
    else if (n == "stats.resident")
      v = 300;
    else if (n == "stats.arenas.4096.pdirty")
      v = 2;
    else if (n == "stats.arenas.4096.pmuzzy")
      v = 1;
    else
      return ENOENT;
    *static_cast<size_t*>(oldp) = v;
    return 0;
  }
};

// Returns a connected descriptor, waiting up to two seconds for the server.
inline int ConnectTo(const std::string& path) {
  sockaddr_un addr{};
  addr.sun_family = AF_UNIX;
  std::strncpy(addr.sun_path, path.c_str(), sizeof(addr.sun_path) - 1);
  for (int i = 0; i < 200; ++i) {
    const int fd = ::socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (::connect(fd, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) == 0) return fd;
    ::close(fd);
    std::this_thread::sleep_for(std::chrono::milliseconds(10));
  }
  return -1;
}

}  // namespace reclaim::test

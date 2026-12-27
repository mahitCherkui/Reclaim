// Entry points for libreclaim.so: started by the loader, never by the host program.
//
// Environment:
//   RECLAIM_SOCKET_DIR  directory for <pid>.sock (default /run/reclaim)
//   RECLAIM_CGROUP_DIR  cgroup v2 directory (default /sys/fs/cgroup)
//   RECLAIM_DISABLE     set to 1 to do nothing
#include <pthread.h>
#include <unistd.h>

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <new>

#include "server.h"

namespace {

// Long enough for a forked child that is about to exec() to be gone.
constexpr int kForkBindDelayMs = 1000;

char g_socket_path[108];  // sizeof(sockaddr_un::sun_path)
char g_socket_dir[96];
char g_cgroup_dir[256];
// Static storage: the library must not allocate from the host's heap.
alignas(reclaim::Server) unsigned char g_storage[sizeof(reclaim::Server)];
reclaim::Server* g_server = nullptr;

bool CopyEnv(const char* name, const char* fallback, char* out, size_t size) {
  const char* v = std::getenv(name);
  if (v == nullptr || *v == '\0') v = fallback;
  return static_cast<size_t>(std::snprintf(out, size, "%s", v)) < size;
}

void StartServer(int delay_ms) {
  std::snprintf(g_socket_path, sizeof(g_socket_path), "%s/%d.sock", g_socket_dir, ::getpid());
  const int rc = g_server->Start(delay_ms);
  if (rc != 0) std::fprintf(stderr, "libreclaim: cannot start: %s; disabled\n", std::strerror(rc));
}

void AfterForkInChild() {
  if (g_server == nullptr) return;
  g_server->AbandonAfterFork();
  StartServer(kForkBindDelayMs);
}

void BeforeFork() {
  if (g_server != nullptr) g_server->BeforeFork();
}

void AfterForkInParent() {
  if (g_server != nullptr) g_server->AfterFork();
}

__attribute__((constructor)) void OnLoad() {
  const char* disable = std::getenv("RECLAIM_DISABLE");
  if (disable != nullptr && std::strcmp(disable, "1") == 0) return;
  if (!CopyEnv("RECLAIM_SOCKET_DIR", "/run/reclaim", g_socket_dir, sizeof(g_socket_dir)) ||
      !CopyEnv("RECLAIM_CGROUP_DIR", "/sys/fs/cgroup", g_cgroup_dir, sizeof(g_cgroup_dir))) {
    std::fprintf(stderr, "libreclaim: directory name too long; disabled\n");
    return;
  }
  // LD_PRELOAD also reaches shells and health checks. Without a socket directory
  // or jemalloc there is nothing to serve.
  if (::access(g_socket_dir, W_OK) != 0) return;
  const reclaim::Jemalloc jemalloc = reclaim::Jemalloc::Find();
  if (!jemalloc.available()) {
    std::fprintf(stderr, "libreclaim: no usable jemalloc 5 in pid %d; disabled\n", ::getpid());
    return;
  }
  g_server = new (g_storage) reclaim::Server(g_socket_path, g_cgroup_dir, jemalloc);
  // Handlers for before a fork run in reverse order, so ours runs before jemalloc takes its locks.
  pthread_atfork(BeforeFork, AfterForkInParent, AfterForkInChild);
  StartServer(0);
}

__attribute__((destructor)) void OnUnload() {
  if (g_server != nullptr) g_server->Stop();
}

}  // namespace

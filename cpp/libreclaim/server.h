// The library's single background thread: a Unix socket server.
#pragma once

#include <pthread.h>

#include <array>

#include "cgroup.h"
#include "jemalloc.h"

namespace reclaim {

class Server {
 public:
  // `socket_path` and `cgroup_dir` must outlive the server.
  Server(const char* socket_path, const char* cgroup_dir, Jemalloc jemalloc);
  ~Server();
  Server(const Server&) = delete;
  Server& operator=(const Server&) = delete;

  // Starts the thread. It binds the socket after `delay_ms`. Returns 0 or an errno value.
  int Start(int delay_ms);
  // Stops and joins the thread and removes the socket. Safe to call twice.
  void Stop();
  // For a forked child, where the thread no longer exists: drops the inherited
  // descriptors without touching the parent's socket file.
  void AbandonAfterFork();

 private:
  static constexpr size_t kMaxClients = 4;
  struct Client {
    int fd = -1;
    size_t used = 0;
    wire::Buffer in;
  };

  static void* ThreadMain(void* self);
  void Run();
  int Bind() const;
  void Accept();
  bool OnReadable(Client& c);  // false closes the client
  bool Reply(int fd, wire::Header request);

  const char* socket_path_;
  Cgroup cgroup_;
  Jemalloc jemalloc_;
  std::array<Client, kMaxClients> clients_;
  int listen_fd_ = -1;
  int stop_fd_ = -1;
  int delay_ms_ = 0;
  pthread_t thread_{};
  bool running_ = false;
};

}  // namespace reclaim

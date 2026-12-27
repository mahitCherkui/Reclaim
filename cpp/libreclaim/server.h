// The library's background thread: a Unix socket server. A second thread exists only during a
// purge.
#pragma once

#include <pthread.h>

#include <array>
#include <atomic>

#include "cgroup.h"
#include "descriptor.h"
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
  // For a forked child, where the threads no longer exist: drops the inherited
  // descriptors without touching the parent's socket file.
  void AbandonAfterFork();
  // Around a fork, in the parent: waits for a purge under way, for a moment, and holds off the
  // next.
  void BeforeFork();
  void AfterFork();

 private:
  static constexpr size_t kMaxClients = 8;
  struct Client {
    Descriptor fd;
    size_t used = 0;
    wire::Buffer in;
    bool purging = false;  // waits for the result of a purge; nothing more is read until then
    // A kWatch. The thread wakes at next_us; statistics are due at due_us. `above` is
    // UINT64_MAX when there is no crossing to look for.
    bool watching = false, working_set = false;
    uint64_t above = 0, interval_us = 0, period_us = 0, next_us = 0, due_us = 0;
  };

  static void* ThreadMain(void* self);
  static void* PurgeMain(void* self);
  int StartThread(pthread_t* thread, void* (*main)(void*), void* arg);
  void WaitToStart() const;
  void Run();
  void Listen(uint64_t now_us);
  Descriptor Bind(int* error) const;
  void Accept(uint64_t now_us);
  bool OnReadable(Client& c);  // false closes the client
  bool Parse(Client& c);       // of what was read so far
  bool Reply(Client& c, wire::Header request);
  void BeginPurge(Client& c);
  void DoPurge();
  int PurgeBetweenForks();
  void FinishPurge();
  static void StartWatch(Client& c, const wire::Watch& watch);
  bool Report(Client& c, uint64_t now_us) const;  // false closes the client
  int PollTimeoutMs() const;                      // until there is something to do; -1 for never
  bool ReadStats(wire::Stats* out) const;         // false if a file cannot be read
  void Wake() const;
  static void Drop(Client& c);

  const char* socket_path_;
  Cgroup cgroup_;
  Jemalloc jemalloc_;
  std::array<Client, kMaxClients> clients_;
  Descriptor listen_, wake_read_, wake_write_;
  uint64_t listen_at_us_ = 0;  // when to listen again after a failure; 0 while all is well
  bool wake_lost_ = false;     // the host closed the pipe, so look at the flags now and then
  int delay_ms_ = 0;
  std::atomic<bool> stop_{false};
  pthread_t thread_{};
  bool running_ = false;
  using MinStack = size_t (*)(const pthread_attr_t*);
  MinStack min_stack_ = nullptr;
  std::atomic<int> forks_{0};  // under way
  std::atomic<bool> in_jemalloc_{false};

  // The purge under way. Its thread owns the results until purged_ is set.
  bool purging_ = false, purge_threaded_ = false;
  std::atomic<bool> purged_{false};
  pthread_t purge_thread_{};
  wire::Purged purge_result_;
  int purge_error_ = 0;
  uint64_t purge_cpu_us_ = 0, purge_at_us_ = 0;  // process CPU and time at the last purge
};

}  // namespace reclaim

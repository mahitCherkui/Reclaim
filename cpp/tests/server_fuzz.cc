// Feeds arbitrary bytes to the library's socket server, through a real socket.
#include <poll.h>

#include <cstdlib>

#include "server.h"
#include "test_util.h"

extern "C" int LLVMFuzzerTestOneInput(const uint8_t* data, size_t size) {
  static const reclaim::test::TempDir dir;
  static const std::string path = dir.File("fuzz.sock");
  static const std::string cgroup = dir.str();
  static reclaim::Server server(path.c_str(), cgroup.c_str(),
                                reclaim::Jemalloc(&reclaim::test::FakeJemalloc::Mallctl));
  static const int started = server.Start(0);
  if (started != 0) std::abort();
  const int fd = reclaim::test::ConnectTo(path);
  if (fd < 0) std::abort();  // The server died.
  ::send(fd, data, size, MSG_NOSIGNAL);
  ::shutdown(fd, SHUT_WR);
  // The server must always answer or hang up, never stall.
  pollfd p{fd, POLLIN, 0};
  if (::poll(&p, 1, 5000) <= 0) std::abort();
  ::close(fd);
  return 0;
}

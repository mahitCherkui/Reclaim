// A file descriptor that notices when the host program has taken its number away.
#pragma once

#include <sys/stat.h>
#include <unistd.h>

namespace reclaim {

// Daemons close every descriptor they find when they start, ours included, and the next file they
// open may get the same number. Reading, writing or closing by number alone would then hit the
// host's file. A descriptor is the same as long as it leads to the same inode, which holds for
// sockets, pipes and directories. eventfd is no use here: all of them share one inode.
class Descriptor {
 public:
  Descriptor() = default;
  explicit Descriptor(int fd) : fd_(fd) {
    struct stat st{};
    if (fd_ >= 0 && ::fstat(fd_, &st) == 0) {
      device_ = st.st_dev;
      inode_ = st.st_ino;
    }
  }

  // The number, or -1 if there is none or it is not ours any more.
  int get() const {
    struct stat st{};
    const bool ours =
        fd_ >= 0 && ::fstat(fd_, &st) == 0 && st.st_dev == device_ && st.st_ino == inode_;
    return ours ? fd_ : -1;
  }
  bool empty() const { return fd_ < 0; }
  // Closes the descriptor if it is still ours, and forgets it.
  void Close() {
    if (const int fd = get(); fd >= 0) ::close(fd);
    fd_ = -1;
  }

 private:
  int fd_ = -1;
  dev_t device_ = 0;
  ino_t inode_ = 0;
};

}  // namespace reclaim

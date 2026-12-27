// Wire format between libreclaim and reclaim-agentd.
//
// Every message is a 12-byte header followed by `length` bytes of payload:
//   magic "RCLM" | version u8 | type u8 | reserved u16 | length u32
// Payloads are arrays of little-endian u64. A reader ignores fields it does not
// know and treats missing ones as zero, so fields can be appended safely.
#pragma once

#include <array>
#include <cstddef>
#include <cstdint>
#include <cstring>
#include <optional>
#include <span>
#include <type_traits>

namespace reclaim::wire {

inline constexpr std::array<uint8_t, 4> kMagic = {'R', 'C', 'L', 'M'};
inline constexpr uint8_t kVersion = 1;
inline constexpr size_t kHeaderSize = 12;
inline constexpr size_t kMaxFields = 32;
inline constexpr size_t kMaxPayload = kMaxFields * 8;
inline constexpr size_t kMaxMessage = kHeaderSize + kMaxPayload;

enum class Type : uint8_t {
  kGetUsage = 1,
  kGetStats = 2,
  kPurge = 3,
  kWatch = 4,  // answered with kStats every period and kUsage on a crossing or during a purge
  kUsage = 0x81,
  kStats = 0x82,
  kPurged = 0x83,
  kError = 0xFF,
};

// Field order is the wire order. Only append.
struct Usage {
  uint64_t current = 0, max = 0, oom_kills = 0, inactive_file = 0;
};
// What is left once the kernel has dropped the page cache nobody uses.
inline uint64_t WorkingSet(const Usage& u) {
  return u.current > u.inactive_file ? u.current - u.inactive_file : 0;
}
struct Stats {
  uint64_t current = 0, max = 0, anon = 0, inactive_file = 0, oom_kills = 0;
  uint64_t psi_avg10_centi = 0, psi_total_us = 0;
  uint64_t allocated = 0, active = 0, resident = 0, dirty = 0, muzzy = 0;
  uint64_t active_file = 0, shmem = 0, kernel = 0, swap = 0;
};
// Asks for statistics now and every `period_ms`, and for one more reading as soon as a check, made
// every `interval_ms`, finds usage at `above`. After that one, only the statistics continue.
// Another request on the same connection ends the watch.
struct Watch {
  uint64_t above = 0, interval_ms = 0, period_ms = 0;
  uint64_t working_set = 0;  // not 0: compare usage without inactive_file
};
struct Purged {
  uint64_t before = 0, after = 0, duration_us = 0;
  // CPU the purge costs: what it used itself, and what faulting all of it in again would use.
  uint64_t cost_us = 0;
  // CPU the process used since the last purge, or since this library started, and how long ago that
  // was.
  uint64_t cpu_us = 0, elapsed_us = 0;
};
struct Error {
  uint64_t code = 0;  // errno value
};

struct Header {
  Type type{};
  uint32_t length = 0;
};

namespace detail {
inline void PutLe(uint8_t* p, uint64_t v, size_t bytes) {
  for (size_t i = 0; i < bytes; ++i) p[i] = static_cast<uint8_t>(v >> (8 * i));
}
inline uint64_t GetLe(const uint8_t* p, size_t bytes) {
  uint64_t v = 0;
  for (size_t i = 0; i < bytes; ++i) v |= static_cast<uint64_t>(p[i]) << (8 * i);
  return v;
}
template <typename T>
inline constexpr size_t kFields = sizeof(T) / sizeof(uint64_t);
}  // namespace detail

// Returns nullopt for anything that is not a well-formed version 1 header.
inline std::optional<Header> ParseHeader(std::span<const uint8_t> in) {
  if (in.size() < kHeaderSize || std::memcmp(in.data(), kMagic.data(), kMagic.size()) != 0 ||
      in[4] != kVersion || detail::GetLe(&in[6], 2) != 0) {
    return std::nullopt;
  }
  const auto length = static_cast<uint32_t>(detail::GetLe(&in[8], 4));
  if (length > kMaxPayload || length % 8 != 0) return std::nullopt;
  return Header{static_cast<Type>(in[5]), length};
}

inline void WriteHeader(uint8_t* out, Type type, size_t length) {
  std::memcpy(out, kMagic.data(), kMagic.size());
  out[4] = kVersion;
  out[5] = static_cast<uint8_t>(type);
  detail::PutLe(&out[6], 0, 2);
  detail::PutLe(&out[8], length, 4);
}

using Buffer = std::array<uint8_t, kMaxMessage>;

// Encodes a header-only message. Returns its size.
inline size_t Encode(Buffer& out, Type type) {
  WriteHeader(out.data(), type, 0);
  return kHeaderSize;
}

template <typename T>
size_t Encode(Buffer& out, Type type, const T& msg) {
  static_assert(std::is_trivially_copyable_v<T> && sizeof(T) % 8 == 0);
  std::array<uint64_t, detail::kFields<T>> fields;
  static_assert(fields.size() <= kMaxFields);
  std::memcpy(fields.data(), &msg, sizeof(T));
  WriteHeader(out.data(), type, sizeof(T));
  for (size_t i = 0; i < fields.size(); ++i) detail::PutLe(&out[kHeaderSize + 8 * i], fields[i], 8);
  return kHeaderSize + sizeof(T);
}

template <typename T>
T Decode(std::span<const uint8_t> payload) {
  std::array<uint64_t, detail::kFields<T>> fields{};
  for (size_t i = 0; i < fields.size() && (i + 1) * 8 <= payload.size(); ++i) {
    fields[i] = detail::GetLe(&payload[8 * i], 8);
  }
  T msg;
  std::memcpy(static_cast<void*>(&msg), fields.data(), sizeof(T));
  return msg;
}

}  // namespace reclaim::wire

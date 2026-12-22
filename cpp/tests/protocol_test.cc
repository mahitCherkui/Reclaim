#include "protocol.h"

#include <gtest/gtest.h>

namespace reclaim::wire {
namespace {

TEST(Protocol, RoundTrip) {
  Stats in;
  in.current = 1;
  in.max = UINT64_MAX;
  in.muzzy = 0x0102030405060708;
  Buffer buf;
  const size_t size = Encode(buf, Type::kStats, in);
  const auto header = ParseHeader({buf.data(), size});
  ASSERT_TRUE(header);
  EXPECT_EQ(header->type, Type::kStats);
  EXPECT_EQ(header->length, size - kHeaderSize);
  const auto out = Decode<Stats>({buf.data() + kHeaderSize, header->length});
  EXPECT_EQ(out.current, in.current);
  EXPECT_EQ(out.max, in.max);
  EXPECT_EQ(out.muzzy, in.muzzy);
}

TEST(Protocol, IsLittleEndianOnTheWire) {
  Buffer buf;
  Encode(buf, Type::kError, Error{0x0102});
  EXPECT_EQ(buf[8], 8);
  EXPECT_EQ(buf[kHeaderSize], 0x02);
  EXPECT_EQ(buf[kHeaderSize + 1], 0x01);
}

TEST(Protocol, RejectsBadHeaders) {
  Buffer good;
  Encode(good, Type::kGetUsage);
  EXPECT_TRUE(ParseHeader({good.data(), kHeaderSize}));
  EXPECT_FALSE(ParseHeader({good.data(), kHeaderSize - 1}));
  for (const size_t i : {0U, 4U, 6U, 11U}) {  // magic, version, reserved, length too large
    Buffer bad = good;
    bad[i] ^= 0x7F;
    EXPECT_FALSE(ParseHeader({bad.data(), kHeaderSize})) << "byte " << i;
  }
  Buffer unaligned = good;
  unaligned[8] = 7;
  EXPECT_FALSE(ParseHeader({unaligned.data(), kHeaderSize}));
}

TEST(Protocol, OlderAndNewerPeersInteroperate) {
  Buffer buf;
  Encode(buf, Type::kUsage, Usage{5, 6, 7});
  // An older sender omits trailing fields.
  const auto old = Decode<Usage>({buf.data() + kHeaderSize, 8});
  EXPECT_EQ(old.current, 5U);
  EXPECT_EQ(old.oom_kills, 0U);
  // A newer sender adds fields this reader ignores.
  Encode(buf, Type::kStats, Stats{});
  EXPECT_EQ(Decode<Usage>({buf.data() + kHeaderSize, sizeof(Stats)}).current, 0U);
}

}  // namespace
}  // namespace reclaim::wire

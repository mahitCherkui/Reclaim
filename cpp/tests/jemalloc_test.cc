#include "jemalloc.h"

#include <gtest/gtest.h>

#include <cerrno>

#include "test_util.h"

namespace reclaim {
namespace {

using test::FakeJemalloc;

class JemallocTest : public ::testing::Test {
  void SetUp() override { FakeJemalloc::Reset(); }
};

TEST_F(JemallocTest, UsesJemallocsPageSizeAndRefreshesTheEpoch) {
  const Jemalloc j(&FakeJemalloc::Mallctl);
  ASSERT_TRUE(j.available());
  wire::Stats s;
  j.ReadStats(&s);
  EXPECT_TRUE(FakeJemalloc::epoch_refreshed);
  EXPECT_EQ(s.dirty, 2U * 65536);
  EXPECT_EQ(s.muzzy, 65536U);
  EXPECT_EQ(s.allocated, 100U);
}

TEST_F(JemallocTest, PurgePassesNoValues) {
  EXPECT_EQ(Jemalloc(&FakeJemalloc::Mallctl).Purge(), 0);
  EXPECT_EQ(FakeJemalloc::purges, 1);
}

TEST_F(JemallocTest, IsUnavailableWithoutStatsOrSymbol) {
  FakeJemalloc::stats_enabled = false;
  EXPECT_FALSE(Jemalloc(&FakeJemalloc::Mallctl).available());
  FakeJemalloc::stats_enabled = true;
  FakeJemalloc::version = "4.5.0-0-g0";
  EXPECT_FALSE(Jemalloc(&FakeJemalloc::Mallctl).available());
  FakeJemalloc::version = "5.2.1-0-g0";
  EXPECT_TRUE(Jemalloc(&FakeJemalloc::Mallctl).available());
  const Jemalloc none(nullptr);
  EXPECT_FALSE(none.available());
  EXPECT_EQ(none.Purge(), ENOTSUP);
  wire::Stats s;
  none.ReadStats(&s);  // Must not crash.
  EXPECT_EQ(s.dirty, 0U);
}

}  // namespace
}  // namespace reclaim

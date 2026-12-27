#include "cgroup.h"

#include <gtest/gtest.h>
#include <sys/resource.h>

#include "test_util.h"

namespace reclaim {
namespace {

TEST(CgroupParse, Values) {
  EXPECT_EQ(ParseValue("123\n"), 123U);
  EXPECT_EQ(ParseValue("max\n"), UINT64_MAX);
  EXPECT_EQ(ParseValue(""), 0U);
  EXPECT_EQ(ParseValue("junk"), 0U);
  EXPECT_EQ(ParseValue("18446744073709551615"), UINT64_MAX);
  EXPECT_EQ(ParseValue("99999999999999999999999"), UINT64_MAX);
}

TEST(CgroupParse, KeyedMatchesWholeKeyAtLineStart) {
  constexpr std::string_view text = "oom 1\noom_kill 2\nx_oom 9\nlast 7";
  EXPECT_EQ(ParseKeyed(text, "oom"), 1U);
  EXPECT_EQ(ParseKeyed(text, "oom_kill"), 2U);
  EXPECT_EQ(ParseKeyed(text, "last"), 7U);
  EXPECT_EQ(ParseKeyed(text, "missing"), 0U);
}

TEST(CgroupParse, Pressure) {
  uint64_t avg = 1, total = 1;
  ParsePressure("some avg10=1.05 avg60=0.00 avg300=0.00 total=42\nfull avg10=9.99 total=1\n", &avg,
                &total);
  EXPECT_EQ(avg, 105U);
  EXPECT_EQ(total, 42U);
  ParsePressure("", &avg, &total);
  EXPECT_EQ(avg, 0U);
  EXPECT_EQ(total, 0U);
}

TEST(Cgroup, ReadsAFakeDirectory) {
  test::TempDir dir;
  test::WriteFakeCgroup(dir);
  const std::string path = dir.str();
  const Cgroup cg(path.c_str());
  wire::Stats s;
  cg.ReadStats(&s);
  EXPECT_EQ(s.current, 1000000U);
  EXPECT_EQ(s.max, 2000000U);
  EXPECT_EQ(s.anon, 700000U);
  EXPECT_EQ(s.inactive_file, 4096U);
  EXPECT_EQ(s.oom_kills, 2U);
  EXPECT_EQ(s.psi_avg10_centi, 1234U);
  EXPECT_EQ(s.psi_total_us, 5678U);
}

TEST(Cgroup, MissingFilesAreNotFatal) {
  test::TempDir dir;
  dir.Write("memory.current", "7");
  wire::Usage u;
  EXPECT_TRUE(Cgroup(dir.str().c_str()).ReadUsage(&u));
  EXPECT_EQ(u.current, 7U);
  EXPECT_EQ(u.max, UINT64_MAX);
  EXPECT_EQ(u.oom_kills, 0U);
  const Cgroup missing("/does/not/exist");
  EXPECT_FALSE(missing.ok());
  EXPECT_FALSE(missing.ReadUsage(&u));
}

// Zeros would look like a reading: every OOM kill so far would count as new afterwards.
TEST(Cgroup, FilesThatCannotBeReadAreAFailure) {
  test::TempDir dir;
  test::WriteFakeCgroup(dir);
  const Cgroup c(dir.str().c_str());
  rlimit old{};
  ::getrlimit(RLIMIT_NOFILE, &old);
  const rlimit none{0, old.rlim_max};
  ::setrlimit(RLIMIT_NOFILE, &none);
  wire::Usage u;
  wire::Stats s;
  const bool usage = c.ReadUsage(&u), stats = c.ReadStats(&s);
  const uint64_t current = c.ReadCurrent();
  ::setrlimit(RLIMIT_NOFILE, &old);
  EXPECT_FALSE(usage);
  EXPECT_FALSE(stats);
  EXPECT_EQ(current, 0U);
  EXPECT_TRUE(c.ReadStats(&s));
}

}  // namespace
}  // namespace reclaim

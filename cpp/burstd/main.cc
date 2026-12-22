// burstd: a test server that allocates in bursts, then goes quiet.
#include <algorithm>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <exception>
#include <string>
#include <thread>

#include "burst.h"
#include "http.h"
#include "jemalloc_stats.h"

namespace {

constexpr uint64_t kMiB = 1024 * 1024;

uint64_t EnvNumber(const char* name, uint64_t fallback) {
  const char* v = std::getenv(name);
  return v != nullptr && *v != '\0' ? std::strtoull(v, nullptr, 10) : fallback;
}

std::string Elapsed(std::chrono::steady_clock::time_point start) {
  const auto us = std::chrono::duration_cast<std::chrono::microseconds>(
      std::chrono::steady_clock::now() - start);
  return "\"duration_us\":" + std::to_string(us.count());
}

}  // namespace

int main() try {
  // Not BURSTD_PORT: Kubernetes sets that to a URL for a Service named burstd.
  const auto port = static_cast<uint16_t>(EnvNumber("BURSTD_LISTEN_PORT", 8080));
  burstd::Workload workload(std::max<uint64_t>(1, EnvNumber("BURSTD_THREADS", 4)));
  workload.SetLive(EnvNumber("BURSTD_LIVE_MB", 0) * kMiB);

  return burstd::Serve(port, [&](const burstd::Request& r) -> burstd::Response {
    const auto start = std::chrono::steady_clock::now();
    if (r.path == "/healthz") return {200, "{\"ok\":true}\n"};
    if (r.path == "/stats") return {200, burstd::StatsJson()};
    if (r.path == "/work") {
      return {200, "{\"hash\":" + std::to_string(burstd::Workload::Work()) + "}\n"};
    }
    if (r.path != "/burst" && r.path != "/purge" && r.path != "/live" &&
        r.path != "/fragment") {
      return {404, "{\"error\":\"not found\"}\n"};
    }
    if (r.method != "POST") return {405, "{\"error\":\"use POST\"}\n"};
    if (r.path == "/burst") {
      workload.Burst(r.Number("mb", 256) * kMiB, r.Number("hold_ms", 1000),
                     r.Number("ramp_ms", 0));
      return {200, "{" + Elapsed(start) + "}\n"};
    }
    if (r.path == "/fragment") {
      workload.Fragment(r.Number("mb", 0) * kMiB);
      return {200, "{" + Elapsed(start) + "}\n"};
    }
    if (r.path == "/live") {
      workload.SetLive(r.Number("mb", 0) * kMiB);
      return {200, "{" + Elapsed(start) + "}\n"};
    }
    const int rc = burstd::PurgeAll();
    return {rc == 0 ? 200 : 500, "{\"rc\":" + std::to_string(rc) + "," + Elapsed(start) + "}\n"};
  });
} catch (const std::exception& e) {
  std::fprintf(stderr, "burstd: %s\n", e.what());
  return 1;
}

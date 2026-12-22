// A deliberately small HTTP/1.1 server: enough for test traffic, no dependencies.
#pragma once

#include <cstdint>
#include <functional>
#include <map>
#include <string>

namespace burstd {

struct Request {
  std::string method;
  std::string path;
  std::map<std::string, std::string> query;

  // Returns the query value as a number, or `fallback` if absent or invalid.
  uint64_t Number(const std::string& key, uint64_t fallback) const;
};

struct Response {
  int status = 200;
  std::string body;
  std::string content_type = "application/json";
};

using Handler = std::function<Response(const Request&)>;

// Listens on `port` and serves until SIGTERM/SIGINT. Uses one thread per
// connection with keep-alive. Returns a process exit code.
int Serve(uint16_t port, const Handler& handler);

}  // namespace burstd

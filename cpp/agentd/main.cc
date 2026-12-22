// reclaim-agentd: serves one container's memory statistics and purges over gRPC.
//
//   reclaim-agentd serve               run the sidecar
//   reclaim-agentd install <dir>       copy libreclaim.so into <dir> (init container)
#include <grpcpp/grpcpp.h>
#include <malloc.h>

#include <csignal>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <sstream>

#include "service.h"

namespace {

constexpr const char* kLibrary = "/usr/local/lib/libreclaim.so";

std::string Env(const char* name, const std::string& fallback) {
  const char* v = std::getenv(name);
  return v != nullptr && *v != '\0' ? v : fallback;
}

std::string ReadFile(const std::string& path) {
  std::ifstream in(path, std::ios::binary);
  if (!in) throw std::runtime_error("cannot read " + path);
  std::ostringstream s;
  s << in.rdbuf();
  return s.str();
}

int Install(const std::filesystem::path& dir) {
  // Copy then rename, so a process never loads a half-written library.
  const auto temp = dir / ".libreclaim.so.tmp";
  std::filesystem::copy_file(kLibrary, temp, std::filesystem::copy_options::overwrite_existing);
  std::filesystem::permissions(temp, std::filesystem::perms{0755});
  std::filesystem::rename(temp, dir / "libreclaim.so");
  return 0;
}

std::shared_ptr<grpc::ServerCredentials> Credentials() {
  const std::string dir = Env("RECLAIM_TLS_DIR", "");
  if (dir.empty()) {
    if (Env("RECLAIM_INSECURE", "") != "1") {
      throw std::runtime_error(
          "set RECLAIM_TLS_DIR, or RECLAIM_INSECURE=1 to serve without authentication");
    }
    std::cerr << "agentd: WARNING: serving without TLS; anyone who can reach this port can purge\n";
    return grpc::InsecureServerCredentials();
  }
  grpc::SslServerCredentialsOptions options(
      GRPC_SSL_REQUEST_AND_REQUIRE_CLIENT_CERTIFICATE_AND_VERIFY);
  options.pem_root_certs = ReadFile(dir + "/ca.crt");
  options.pem_key_cert_pairs.push_back({ReadFile(dir + "/tls.key"), ReadFile(dir + "/tls.crt")});
  return grpc::SslServerCredentials(options);
}

int Serve() {
  // Signals are taken by sigwait below, so block them before any thread starts.
  sigset_t signals;
  sigemptyset(&signals);
  sigaddset(&signals, SIGTERM);
  sigaddset(&signals, SIGINT);
  pthread_sigmask(SIG_BLOCK, &signals, nullptr);

  reclaim::agent::ServiceOptions options;
  options.socket_dir = Env("RECLAIM_SOCKET_DIR", options.socket_dir);
  options.min_purge_interval =
      std::chrono::milliseconds(std::stoul(Env("RECLAIM_MIN_PURGE_INTERVAL_MS", "5000")));
  if (!Env("RECLAIM_TLS_DIR", "").empty()) {
    options.required_client = Env("RECLAIM_CLIENT_NAME", "reclaim-operator");
  }
  reclaim::agent::AgentService service(options);

  const std::string address = Env("RECLAIM_LISTEN", "0.0.0.0:9443");
  grpc::ServerBuilder builder;
  grpc::ResourceQuota quota;
  quota.SetMaxThreads(16);
  quota.Resize(16 << 20);
  builder.SetResourceQuota(quota);
  builder.SetMaxReceiveMessageSize(4096);
  builder.SetSyncServerOption(grpc::ServerBuilder::NUM_CQS, 1);
  builder.SetSyncServerOption(grpc::ServerBuilder::MAX_POLLERS, 1);
  int port = 0;
  builder.AddListeningPort(address, Credentials(), &port);
  builder.RegisterService(&service);
  const std::unique_ptr<grpc::Server> server = builder.BuildAndStart();
  if (!server || port == 0) throw std::runtime_error("cannot listen on " + address);
  std::cerr << "agentd: serving on " << address << ", sockets in " << options.socket_dir << "\n";

  int signal = 0;
  sigwait(&signals, &signal);
  service.Shutdown();
  server->Shutdown(std::chrono::system_clock::now() + std::chrono::seconds(2));
  return 0;
}

}  // namespace

int main(int argc, char** argv) try {
  mallopt(M_ARENA_MAX, 2);  // The sidecar's own memory counts against what it saves.
  const std::string command = argc > 1 ? argv[1] : "";
  if (command == "serve" && argc == 2) return Serve();
  if (command == "install" && argc == 3) return Install(argv[2]);
  std::cerr << "usage: reclaim-agentd serve | install <dir>\n";
  return 2;
} catch (const std::exception& e) {
  std::cerr << "agentd: " << e.what() << "\n";
  return 1;
}

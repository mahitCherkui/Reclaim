// reclaim-agentd: serves one container's memory statistics and purges over gRPC.
//
//   reclaim-agentd serve               run the sidecar
//   reclaim-agentd install <dir>       copy libreclaim.so into <dir> (init container)
#include <grpcpp/grpcpp.h>
#include <grpcpp/security/tls_certificate_provider.h>
#include <grpcpp/security/tls_credentials_options.h>
#include <malloc.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <unistd.h>

#include <algorithm>
#include <csignal>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <utility>

#include "service.h"

namespace {

constexpr const char* kLibrary = "/usr/local/lib/libreclaim.so";

std::string Env(const char* name, const std::string& fallback) {
  const char* v = std::getenv(name);
  return v != nullptr && *v != '\0' ? v : fallback;
}

// Waits until the certificates can be read. A sidecar that exits instead makes the whole pod
// unready, and with it the service, which needs none of this. False if a signal ended the wait.
bool WaitForCertificates(const std::string& dir, const sigset_t& signals) {
  bool told = false;
  for (;;) {
    std::string missing;
    for (const char* name : {"ca.crt", "tls.crt", "tls.key"}) {
      const std::string path = dir + "/" + name;
      if (std::ifstream file(path, std::ios::binary);
          file.peek() == std::ifstream::traits_type::eof()) {
        missing = path;
      }
    }
    if (missing.empty()) return true;
    if (!std::exchange(told, true)) std::cerr << "agentd: waiting: cannot read " << missing << "\n";
    const timespec pause{.tv_sec = 1, .tv_nsec = 0};
    if (sigtimedwait(&signals, nullptr, &pause) > 0) return false;
  }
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
    std::cerr << "agentd: WARNING: serving without TLS; anyone who can reach this port can purge\n";
    return grpc::InsecureServerCredentials();
  }
  const std::string ca = dir + "/ca.crt", cert = dir + "/tls.crt", key = dir + "/tls.key";
  // Kubernetes replaces the files when the secret changes. The provider looks for that, so a
  // rotation needs no restart of the pod.
  // At least 1: gRPC would read the files without a pause.
  const auto refresh =
      static_cast<unsigned>(std::max(1UL, std::stoul(Env("RECLAIM_TLS_REFRESH_S", "60"))));
  grpc::experimental::TlsServerCredentialsOptions options(
      std::make_shared<grpc::experimental::FileWatcherCertificateProvider>(key, cert, ca, refresh));
  options.watch_root_certs();
  options.watch_identity_key_cert_pairs();
  options.set_cert_request_type(GRPC_SSL_REQUEST_AND_REQUIRE_CLIENT_CERTIFICATE_AND_VERIFY);
  return grpc::experimental::TlsServerCredentials(options);
}

int Serve() {
  // Signals are taken by sigwait below, so block them before any thread starts.
  sigset_t signals;
  sigemptyset(&signals);
  sigaddset(&signals, SIGTERM);
  sigaddset(&signals, SIGINT);
  pthread_sigmask(SIG_BLOCK, &signals, nullptr);

  const std::string tls = Env("RECLAIM_TLS_DIR", "");
  if (!tls.empty() && !WaitForCertificates(tls, signals)) return 0;

  reclaim::agent::ServiceOptions options;
  options.socket_dir = Env("RECLAIM_SOCKET_DIR", options.socket_dir);
  options.min_purge_interval =
      std::chrono::milliseconds(std::stoul(Env("RECLAIM_MIN_PURGE_INTERVAL_MS", "5000")));
  if (!tls.empty()) {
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

// Runs Serve in a child and starts it again whenever it ends. If the container exited instead,
// Kubernetes would call the whole pod unready and take the service, which is fine, out of its load
// balancer: for longer after each crash.
int Supervise() {
  // Starting again would not cure this one.
  if (Env("RECLAIM_TLS_DIR", "").empty() && Env("RECLAIM_INSECURE", "") != "1") {
    throw std::runtime_error(
        "set RECLAIM_TLS_DIR, or RECLAIM_INSECURE=1 to serve without authentication");
  }
  sigset_t signals;
  sigset_t before;
  sigemptyset(&signals);
  sigaddset(&signals, SIGTERM);
  sigaddset(&signals, SIGINT);
  sigaddset(&signals, SIGCHLD);
  sigprocmask(SIG_BLOCK, &signals, &before);
  constexpr time_t kLongest = 30;
  time_t pause = 1;
  for (;;) {
    const auto start = std::chrono::steady_clock::now();
    const pid_t child = fork();
    if (child < 0) throw std::runtime_error("cannot fork");
    if (child == 0) {
      prctl(PR_SET_PDEATHSIG, SIGKILL);
      sigprocmask(SIG_SETMASK, &before, nullptr);
      return Serve();
    }
    int status = 0;
    while (waitpid(child, &status, WNOHANG) == 0) {
      int signal = 0;
      sigwait(&signals, &signal);
      if (signal == SIGCHLD) continue;
      kill(child, SIGTERM);
      waitpid(child, &status, 0);
      return 0;
    }
    if (std::chrono::steady_clock::now() - start > std::chrono::minutes(1)) pause = 1;
    std::cerr << "agentd: ended with "
              << (WIFSIGNALED(status) ? "signal " + std::to_string(WTERMSIG(status))
                                      : "status " + std::to_string(WEXITSTATUS(status)))
              << "; starting again in " << pause << " s\n";
    sigset_t stop = signals;
    sigdelset(&stop, SIGCHLD);
    const timespec wait{.tv_sec = pause, .tv_nsec = 0};
    if (sigtimedwait(&stop, nullptr, &wait) > 0) return 0;
    pause = std::min(2 * pause, kLongest);
  }
}

}  // namespace

int main(int argc, char** argv) try {
  mallopt(M_ARENA_MAX, 2);  // The sidecar's own memory counts against what it saves.
  const std::string command = argc > 1 ? argv[1] : "";
  if (command == "serve" && argc == 2) return Supervise();
  if (command == "install" && argc == 3) return Install(argv[2]);
  std::cerr << "usage: reclaim-agentd serve | install <dir>\n";
  return 2;
} catch (const std::exception& e) {
  std::cerr << "agentd: " << e.what() << "\n";
  return 1;
}

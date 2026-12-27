# syntax=docker/dockerfile:1
# All Reclaim images. Build one with: docker build --target <stage> -f deploy/docker/Dockerfile .

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS toolchain
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl bzip2 make cmake ninja-build pkg-config g++ gdb \
      clang clang-tidy clang-format libclang-rt-dev \
      libgrpc++-dev libprotobuf-dev protobuf-compiler protobuf-compiler-grpc \
      libgtest-dev libgmock-dev libbenchmark-dev git python3 procps \
    && rm -rf /var/lib/apt/lists/*

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS jemalloc
ARG JEMALLOC_VERSION
ARG JEMALLOC_SHA256
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl bzip2 make g++ \
    && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL -o /tmp/j.tar.bz2 \
      https://github.com/jemalloc/jemalloc/releases/download/${JEMALLOC_VERSION}/jemalloc-${JEMALLOC_VERSION}.tar.bz2 \
    && echo "${JEMALLOC_SHA256}  /tmp/j.tar.bz2" | sha256sum -c - \
    && mkdir /tmp/j && tar xjf /tmp/j.tar.bz2 -C /tmp/j --strip-components=1 \
    && cd /tmp/j && ./configure --prefix=/usr/local --disable-static >/dev/null \
    && make -j"$(nproc)" build_lib_shared >/dev/null \
    && make install_lib_shared install_include install_lib_pc >/dev/null

FROM toolchain AS dev
COPY --from=jemalloc /usr/local /usr/local
RUN ldconfig
WORKDIR /src

FROM dev AS cpp-build
COPY cpp /src/cpp
COPY proto /src/proto
RUN cmake -S cpp -B /build -G Ninja -DCMAKE_BUILD_TYPE=RelWithDebInfo -DRECLAIM_BUILD_TESTS=OFF \
    && cmake --build /build

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS burstd
COPY --from=jemalloc /usr/local/lib/libjemalloc.so.2 /usr/local/lib/
RUN ldconfig
COPY --from=cpp-build /build/burstd/burstd /usr/local/bin/burstd
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/burstd"]

# Built on an older distribution, so the library loads into images with glibc 2.35 or newer.
FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS libreclaim-build
RUN apt-get update && apt-get install -y --no-install-recommends g++-12 cmake ninja-build \
    && rm -rf /var/lib/apt/lists/*
COPY cpp /src/cpp
RUN sed -i 's/VERSION 3.25/VERSION 3.22/' /src/cpp/CMakeLists.txt \
    && cmake -S /src/cpp -B /build -G Ninja -DCMAKE_CXX_COMPILER=g++-12 -DCMAKE_BUILD_TYPE=RelWithDebInfo \
         -DRECLAIM_BUILD_TESTS=OFF -DRECLAIM_BUILD_AGENT=OFF -DRECLAIM_BUILD_BURSTD=OFF \
    && cmake --build /build && strip --strip-unneeded /build/libreclaim/libreclaim.so

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS agentd
RUN apt-get update && apt-get install -y --no-install-recommends libgrpc++1.51t64 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=libreclaim-build /build/libreclaim/libreclaim.so /usr/local/lib/libreclaim.so
COPY --from=cpp-build /build/agentd/reclaim-agentd /usr/local/bin/reclaim-agentd
USER 65532:65532
EXPOSE 9443
ENTRYPOINT ["/usr/local/bin/reclaim-agentd"]
CMD ["serve"]

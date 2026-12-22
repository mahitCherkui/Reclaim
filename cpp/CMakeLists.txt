cmake_minimum_required(VERSION 3.25)
project(reclaim LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)
set(CMAKE_EXPORT_COMPILE_COMMANDS ON)

option(RECLAIM_BUILD_TESTS "Build unit and integration tests" ON)
set(RECLAIM_SANITIZE "" CACHE STRING "Sanitizers, e.g. address,undefined or thread")

option(RECLAIM_FUZZ "Build libFuzzer targets (needs clang)" OFF)

find_package(Threads REQUIRED)
add_compile_options(-Wall -Wextra -Wpedantic -Wshadow -Wconversion -Werror)
if(RECLAIM_SANITIZE)
  add_compile_options(-fsanitize=${RECLAIM_SANITIZE} -fno-omit-frame-pointer -fno-sanitize-recover=all)
  add_link_options(-fsanitize=${RECLAIM_SANITIZE})
endif()

if(RECLAIM_FUZZ)
  # Coverage for all our code, not only the target, or the fuzzer is blind.
  add_compile_options(-fsanitize=fuzzer-no-link)
endif()

add_subdirectory(libreclaim)
option(RECLAIM_BUILD_AGENT "Build the gRPC sidecar" ON)
if(RECLAIM_BUILD_AGENT)
  add_subdirectory(agentd)
endif()

# burstd calls mallctl directly, so it is skipped in sanitizer builds, which
# replace the allocator.
option(RECLAIM_BUILD_BURSTD "Build the test server" ON)
if(RECLAIM_BUILD_BURSTD AND NOT RECLAIM_SANITIZE)
  add_subdirectory(burstd)
endif()

if(RECLAIM_BUILD_TESTS)
  enable_testing()
  add_subdirectory(tests)
endif()

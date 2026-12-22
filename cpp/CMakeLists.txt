cmake_minimum_required(VERSION 3.25)
project(reclaim LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)
set(CMAKE_EXPORT_COMPILE_COMMANDS ON)

option(RECLAIM_BUILD_TESTS "Build unit and integration tests" ON)
set(RECLAIM_SANITIZE "" CACHE STRING "Sanitizers, e.g. address,undefined or thread")

find_package(Threads REQUIRED)
add_compile_options(-Wall -Wextra -Wpedantic -Wshadow -Wconversion -Werror)
if(RECLAIM_SANITIZE)
  add_compile_options(-fsanitize=${RECLAIM_SANITIZE} -fno-omit-frame-pointer -fno-sanitize-recover=all)
  add_link_options(-fsanitize=${RECLAIM_SANITIZE})
endif()

# burstd calls mallctl directly, so it is skipped in sanitizer builds, which
# replace the allocator.
if(NOT RECLAIM_SANITIZE)
  add_subdirectory(burstd)
endif()

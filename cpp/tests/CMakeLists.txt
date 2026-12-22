find_package(GTest REQUIRED)
include(GoogleTest)

add_executable(unit_tests protocol_test.cc cgroup_test.cc jemalloc_test.cc server_test.cc concurrency_test.cc)
if(NOT RECLAIM_SANITIZE MATCHES "thread")  # See concurrency_test.cc.
  target_sources(unit_tests PRIVATE service_test.cc)
endif()
target_link_libraries(unit_tests PRIVATE reclaim_core agent_core GTest::gtest_main)
gtest_discover_tests(unit_tests)

if(RECLAIM_FUZZ)
  add_executable(server_fuzz server_fuzz.cc)
  target_link_options(server_fuzz PRIVATE -fsanitize=fuzzer)
  target_link_libraries(server_fuzz PRIVATE reclaim_core)
endif()

if(NOT RECLAIM_SANITIZE)
  add_test(NAME preload_integration
           COMMAND python3 ${CMAKE_CURRENT_SOURCE_DIR}/preload_integration_test.py
                   $<TARGET_FILE:burstd> $<TARGET_FILE:reclaim> $<TARGET_FILE:reclaim-agentd>)
endif()

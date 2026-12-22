# The core is a separate static library so tests can link it without the preload hooks.
add_library(reclaim_core STATIC cgroup.cc jemalloc.cc server.cc)
target_include_directories(reclaim_core PUBLIC ${CMAKE_CURRENT_SOURCE_DIR})
target_link_libraries(reclaim_core PUBLIC Threads::Threads ${CMAKE_DL_LIBS})
set_target_properties(reclaim_core PROPERTIES POSITION_INDEPENDENT_CODE ON CXX_VISIBILITY_PRESET hidden)

add_library(reclaim SHARED preload.cc)
target_link_libraries(reclaim PRIVATE reclaim_core)
set_target_properties(reclaim PROPERTIES CXX_VISIBILITY_PRESET hidden)
if(NOT RECLAIM_SANITIZE)
  # No dependency on the host's libstdc++, and none of our symbols leak into it.
  target_link_options(reclaim PRIVATE -static-libstdc++ -static-libgcc -Wl,--exclude-libs,ALL -Wl,-z,defs)
endif()

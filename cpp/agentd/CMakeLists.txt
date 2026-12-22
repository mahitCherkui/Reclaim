find_package(Protobuf REQUIRED)
find_package(PkgConfig REQUIRED)
pkg_check_modules(GRPCPP REQUIRED IMPORTED_TARGET grpc++)
find_program(GRPC_CPP_PLUGIN grpc_cpp_plugin REQUIRED)

set(PROTO_ROOT ${CMAKE_CURRENT_SOURCE_DIR}/../../proto)
set(PROTO ${PROTO_ROOT}/reclaim/v1/agent.proto)
set(GEN ${CMAKE_CURRENT_BINARY_DIR}/gen)
set(GEN_BASE ${GEN}/reclaim/v1/agent)
file(MAKE_DIRECTORY ${GEN})
add_custom_command(
  OUTPUT ${GEN_BASE}.pb.cc ${GEN_BASE}.pb.h ${GEN_BASE}.grpc.pb.cc ${GEN_BASE}.grpc.pb.h
  COMMAND protobuf::protoc -I ${PROTO_ROOT} --cpp_out=${GEN} --grpc_out=${GEN}
          --plugin=protoc-gen-grpc=${GRPC_CPP_PLUGIN} ${PROTO}
  DEPENDS ${PROTO})

add_library(agent_proto STATIC ${GEN_BASE}.pb.cc ${GEN_BASE}.grpc.pb.cc)
target_compile_options(agent_proto PRIVATE -w)  # Generated code is not ours to lint.
target_include_directories(agent_proto SYSTEM PUBLIC ${GEN})
target_link_libraries(agent_proto PUBLIC PkgConfig::GRPCPP protobuf::libprotobuf)

add_library(agent_core STATIC process_set.cc service.cc)
target_include_directories(agent_core PUBLIC ${CMAKE_CURRENT_SOURCE_DIR} ${CMAKE_CURRENT_SOURCE_DIR}/../libreclaim)
target_link_libraries(agent_core PUBLIC agent_proto Threads::Threads)

add_executable(reclaim-agentd main.cc)
target_link_libraries(reclaim-agentd PRIVATE agent_core)

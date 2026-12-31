# SPDX-License-Identifier: GPL-3.0-or-later
# Functions to simplify handling of extra compiler flags.

include_guard()

include(CheckCCompilerFlag)
include(CheckCSourceCompiles)
include(CheckCXXCompilerFlag)
include(CheckCXXSourceCompiles)
include(CMakePushCheckState)

# Conditionally add an extra compiler flag to C and C++ flags.
#
# Skips the flag when the language flags already match match; otherwise
# probes for support and adds it only if both compilers accept it. result
# comes back MATCHED, ADDED or UNSUPPORTED.
function(add_extra_compiler_flag match flag result)
  cmake_push_check_state()
  set(CMAKE_REQUIRED_FLAGS "-Werror")

  string(MAKE_C_IDENTIFIER "${flag}" flag_name)

  # Both operands quoted: with an empty CMAKE_C_FLAGS the unquoted form used to
  # hand if() the literal string "NOT" as the left operand of MATCHES, which
  # consumed the negation and skipped every optional flag (including the whole
  # hardening set) in any build that did not pass -DCMAKE_C_FLAGS=... itself.
  if(NOT "${CMAKE_C_FLAGS}" MATCHES "${match}")
    check_c_compiler_flag("${flag}" HAVE_C_${flag_name})
  else()
    set(matched_c TRUE)
  endif()

  if(NOT "${CMAKE_CXX_FLAGS}" MATCHES "${match}")
    check_cxx_compiler_flag("${flag}" HAVE_CXX_${flag_name})
  else()
    set(matched_cxx TRUE)
  endif()
  cmake_pop_check_state()

  if(HAVE_C_${flag_name} AND HAVE_CXX_${flag_name})
    add_compile_options("${flag}")
    add_link_options("${flag}")
    set(${result} ADDED PARENT_SCOPE)
  elseif(matched_c OR matched_cxx)
    set(${result} MATCHED PARENT_SCOPE)
  else()
    set(${result} UNSUPPORTED PARENT_SCOPE)
  endif()
endfunction()

# Same as add_extra_compiler_flag, but check for a second flag if the
# first one is unsupported.
function(add_double_extra_compiler_flag match flag1 flag2 result)
  add_extra_compiler_flag("${match}" "${flag1}" flag1_success)

  if(${flag1_success} STREQUAL UNSUPPORTED)
    add_extra_compiler_flag("${match}" "${flag2}" flag2_success)
    set(${result} "${flag2_success}" PARENT_SCOPE)
  else()
    set(${result} "${flag1_success}" PARENT_SCOPE)
  endif()
endfunction()

# Add the highest _FORTIFY_SOURCE level that the libc applies as requested.
#
# The generic flag probe cannot judge this one, because it compiles an empty
# program without asking for optimization. glibc lowers level 3 to 2 with GCC
# older than 12, newer versions with a warning in every file, and tells the level
# it applies in __USE_FORTIFY_LEVEL. Other libcs do not define that macro and
# accept any level. Do not judge by warnings (-Werror) here: an unrelated one in
# the header would silently drop the hardening.
function(add_fortify_source_flag result)
  if("${CMAKE_C_FLAGS} ${CMAKE_CXX_FLAGS}" MATCHES "_FORTIFY_SOURCE")
    message(STATUS "Using the _FORTIFY_SOURCE setting of the compiler flags given to this build")
    set(${result} MATCHED PARENT_SCOPE)
    return()
  endif()

  set(source "
#include <stdio.h>
#if defined(__USE_FORTIFY_LEVEL) && __USE_FORTIFY_LEVEL < _FORTIFY_SOURCE
#error this level is not applied
#endif
int main(void) { return 0; }")

  foreach(level 3 2)
    # Some compilers predefine a level when optimizing (Ubuntu, Alpine). Clear it,
    # so that ours is not a redefinition.
    set(flags -U_FORTIFY_SOURCE "-D_FORTIFY_SOURCE=${level}")

    cmake_push_check_state()
    set(CMAKE_REQUIRED_FLAGS "-O2 -U_FORTIFY_SOURCE -D_FORTIFY_SOURCE=${level}")
    check_c_source_compiles("${source}" HAVE_C_FORTIFY_SOURCE_${level})
    check_cxx_source_compiles("${source}" HAVE_CXX_FORTIFY_SOURCE_${level})
    cmake_pop_check_state()

    if(HAVE_C_FORTIFY_SOURCE_${level} AND HAVE_CXX_FORTIFY_SOURCE_${level})
      message(STATUS "Adding -D_FORTIFY_SOURCE=${level}")
      add_compile_options(${flags})
      add_link_options(${flags})
      set(${result} ADDED PARENT_SCOPE)
      return()
    endif()
  endforeach()

  message(STATUS "Not adding _FORTIFY_SOURCE, the checks for levels 3 and 2 both failed")
  set(${result} UNSUPPORTED PARENT_SCOPE)
endfunction()

# Add a required extra compiler flag to C and C++ flags.
#
# Similar logic to add_extra_compiler_flag, but ignores existing
# instances and throws an error if the flag is not supported.
function(add_required_compiler_flag flag)
  cmake_push_check_state()
  set(CMAKE_REQUIRED_FLAGS "-Werror")

  string(MAKE_C_IDENTIFIER "${flag}" flag_name)

  check_c_compiler_flag("${flag}" HAVE_C_${flag_name})
  check_cxx_compiler_flag("${flag}" HAVE_CXX_${flag_name})
  cmake_pop_check_state()

  if(HAVE_C_${flag_name} AND HAVE_CXX_${flag_name})
    add_compile_options("${flag}")
    add_link_options("${flag}")
  else()
    # The probe compiles with -Werror and inherits the user's CMAKE_<LANG>_FLAGS,
    # so a flag the compiler does not recognise (a warning option from a newer
    # compiler, a bad sanitizer combination) fails EVERY probe, and the flag
    # named here is usually the innocent one (#19915).
    message(FATAL_ERROR "${flag} support is required to build Netdata. If your compiler supports it, a flag already present in CMAKE_C_FLAGS/CMAKE_CXX_FLAGS ('${CMAKE_C_FLAGS}' / '${CMAKE_CXX_FLAGS}') may be failing the probe instead - see CMakeFiles/CMakeError.log for the actual compiler error.")
  endif()
endfunction()

# CMAKE_C_COMPILE_FEATURES is the per-compiler answer this fork wants.
# CMAKE_C_KNOWN_FEATURES would answer the wrong question - it lists what
# CMake itself knows about - and it is a global property besides: read by
# name as a variable, as this fork once did, it is always empty and every
# build silently takes the C11 arm.
if("c_std_17" IN_LIST CMAKE_C_COMPILE_FEATURES)
    set(CMAKE_C_STANDARD 17)
else()
    set(CMAKE_C_STANDARD 11)
endif()

set(CMAKE_CXX_STANDARD 17)

if(USE_CXX_11)
    set(CMAKE_CXX_STANDARD 11)
endif()

set(CMAKE_C_STANDARD_REQUIRED On)
set(CMAKE_CXX_STANDARD_REQUIRED On)

if(USE_MOLD)
        message(CHECK_START "Searching for MOLD linker")
        find_program(MOLD_LINKER NAMES ld.mold mold)

        if(MOLD_LINKER)
                execute_process(COMMAND ${MOLD_LINKER} --version
                                RESULT_VARIABLE MOLD_VERSION_RESULT
                                OUTPUT_VARIABLE MOLD_VERSION)

                if(NOT MOLD_VERSION_RESULT)
                        string(REPLACE "\n" "" MOLD_VERSION "${MOLD_VERSION}")
                        message(CHECK_PASS "found (version: ${MOLD_VERSION})")
                        message(STATUS "Using mold instead of the system default for linking.")
                        add_link_options("-fuse-ld=mold")
                else()
                        message(CHECK_FAIL "failed")
                endif()
        else()
                message(CHECK_FAIL "failed")
        endif()
endif()

message(CHECK_START "Checking for known bad compiler flags")
string(REGEX MATCH "(-Ofast|-ffast-math)" BAD_FLAGS "${CMAKE_C_FLAGS}" "${CMAKE_CXX_FLAGS}")
if(BAD_FLAGS)
  message(CHECK_FAIL "${BAD_FLAGS}")
  message(FATAL_ERROR "Found known bad compiler flag '${BAD_FLAGS}'. This flag allows the compiler to violate the guarantees of the C/C++ standards in ways that are known to break Netdata (and many other things as well). Refusing to build with this compiler flag. Any issues opened about builds that circumvent this check and build with this flag anyway will be closed as invalid.")
else()
  message(CHECK_PASS "none found")
endif()

if(ENABLE_ADDRESS_SANITIZER)
  set(CMAKE_C_FLAGS "${CMAKE_C_FLAGS} -fsanitize=address -fno-omit-frame-pointer")

  # Instrumentation alone is not enough. Large parts of libnetdata allocate from
  # pools (ARAL, the dictionary allocators, STRING, onewayalloc), so a freed
  # object stays inside a page that is still allocated and AddressSanitizer sees
  # nothing. Those subsystems fall back to plain malloc/free only when
  # FSANITIZE_ADDRESS is defined, which nothing set until now - so an
  # ENABLE_ADDRESS_SANITIZER build was blind to use-after-free in every pooled
  # allocator. Define it here so the option means what its name implies.
  add_compile_definitions(FSANITIZE_ADDRESS)
endif()

# CMAKE_CXX_FLAGS picks the above up further down this file, and CMake uses
# CMAKE_CXX_FLAGS on the link line too, so no separate CXX or linker flag is
# needed here.

if(STATIC_BUILD)
  add_required_compiler_flag("-static")

  set(CMAKE_EXE_LINKER_FLAGS "${CMAKE_EXE_LINKER_FLAGS} -static")
endif()

if(USE_LTO)
  if(OS_WINDOWS)
    message(WARNING "LTO not supported on Windows, not checking for it")
  else()
    include(CheckIPOSupported)

    message(CHECK_START "Checking for LTO support")
    check_ipo_supported(RESULT HAVE_LTO)

    if(HAVE_LTO)
      message(CHECK_PASS "supported")
      set(CMAKE_INTERPROCEDURAL_OPTIMIZATION TRUE)

      if(CMAKE_C_COMPILER_ID STREQUAL "GNU")
        if(CMAKE_C_COMPILER_VERSION VERSION_GREATER_EQUAL 10.0)
          list(APPEND CMAKE_C_COMPILE_OPTIONS_IPO "-flto=auto")
          list(APPEND CMAKE_CXX_COMPILE_OPTIONS_IPO "-flto=auto")
        endif()
      #elseif(CMAKE_C_COMPILER_ID STREQUAL "Clang")
        #list(APPEND CMAKE_C_COMPILE_OPTIONS_IPO "-flto=thin")
        #list(APPEND CMAKE_CXX_COMPILE_OPTIONS_IPO "-flto=thin")
      endif()
    else()
      message(CHECK_FAIL "not supported")
    endif()
  endif()
else()
  message(STATUS "Not checking for LTO support as it has been explicitly disabled")
endif()

set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} ${CMAKE_C_FLAGS}")

add_required_compiler_flag("-fexceptions")

if(NOT ${DISABLE_HARDENING})
  add_double_extra_compiler_flag("stack-protector" "-fstack-protector-strong" "-fstack-protector" HAVE_STACK_PROTECTOR)
  add_fortify_source_flag(HAVE_FORTIFY_SOURCE)
  add_extra_compiler_flag("stack-clash-protection" "-fstack-clash-protection" HAVE_STACK_CLASH_PROTECTION)
  add_extra_compiler_flag("-fcf-protection" "-fcf-protection=full" HAVE_CFI)
  add_extra_compiler_flag("branch-protection" "-mbranch-protection=standard" HAVE_BRANCH_PROTECTION)
endif()

foreach(FLAG function-sections data-sections)
  add_extra_compiler_flag("${FLAG}" "-f${FLAG}" HAVE_${FLAG})
endforeach()

add_extra_compiler_flag("-Wbuiltin-macro-redefined" "-Wno-builtin-macro-redefined" HAVE_MACRO)

--- packaging/cmake/Modules/NetdataDlib.cmake.orig
+++ packaging/cmake/Modules/NetdataDlib.cmake
@@ -1,60 +1,12 @@
 # SPDX-License-Identifier: GPL-3.0-or-later
-# Functions and macros for handling of dlib
-
 include_guard()

 function(netdata_bundle_dlib)
-  include(FetchContent)
-  include(NetdataFetchContentExtra)
-
-  message(STATUS "Preparing vendored copy of dlib")
-
-  if(NETDATA_DLIB_SOURCE_DIR)
-    set(FETCHCONTENT_SOURCE_DIR_DLIB "${NETDATA_DLIB_SOURCE_DIR}")
-    message(STATUS "Using local dlib source: ${NETDATA_DLIB_SOURCE_DIR}")
-  endif()
-
-  set(repo https://github.com/davisking/dlib.git)
-  set(tag 636c0bcd1e4f428d167699891bc12b404d2d1b41) # v19.24.8
-
-  # CMP0077 NEW so the DLIB_* values below override dlib's own option() defaults.
-  set(CMAKE_POLICY_DEFAULT_CMP0077 NEW)
-  # Everything the ML feature does not need stays off: each of these pulls a
-  # transitive dependency (GUI toolkit, image codecs, BLAS/LAPACK, CUDA) the
-  # agent does not ship.
-  set(DLIB_NO_GUI_SUPPORT ON)
-  set(DLIB_JPEG_SUPPORT OFF)
-  set(DLIB_LINK_WITH_SQLITE3 OFF)
-  set(DLIB_USE_BLAS OFF)
-  set(DLIB_USE_LAPACK OFF)
-  set(DLIB_USE_CUDA OFF)
-  set(DLIB_PNG_SUPPORT OFF)
-  set(DLIB_GIF_SUPPORT OFF)
-  set(DLIB_WEBP_SUPPORT OFF)
-  set(DLIB_JXL_SUPPORT OFF)
-  set(DLIB_USE_MKL_FFT OFF)
-  set(DLIB_USE_FFMPEG OFF)
-
-  if(CMAKE_VERSION VERSION_GREATER_EQUAL 3.28)
-    FetchContent_Declare(dlib
-      GIT_REPOSITORY ${repo}
-      GIT_TAG ${tag}
-      EXCLUDE_FROM_ALL
-    )
-  else()
-    FetchContent_Declare(dlib
-      GIT_REPOSITORY ${repo}
-      GIT_TAG ${tag}
-    )
-  endif()
-
-  FetchContent_MakeAvailable_NoInstall(dlib)
-
-  message(STATUS "Finished preparing vendored copy of dlib")
+  find_package(dlib CONFIG REQUIRED)
 endfunction()

 function(netdata_add_dlib_to_target _target)
-  get_target_property(NETDATA_DLIB_INCLUDE_DIRS dlib INTERFACE_INCLUDE_DIRECTORIES)
-  target_include_directories(${_target} PRIVATE ${NETDATA_DLIB_INCLUDE_DIRS})
-  target_link_libraries(${_target} PRIVATE dlib)
+  find_package(dlib CONFIG REQUIRED)
+  # The imported target also links system SQLite ahead of the bundled SQLite archive.
+  target_link_libraries(${_target} PRIVATE "$<TARGET_FILE:dlib::dlib>")
 endfunction()

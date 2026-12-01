# check_zephyr_patches.cmake -- refuse to build against a Zephyr tree that is
# missing any of the fixes this app carries in patches/.
#
#   cmake -DPATCH_DIR=<extio-zephyr>/patches -DZEPHYR_BASE=<zephyr> -P this
#
# WHY. The patches live here as files and are applied by hand to the shared
# ~/zephyrproject tree (CHEATSHEET "Patches"). A `west update` reverts them
# without a word, and the image still builds, boots and passes a bench check:
# the fixes are for failures that take a rig to show (enet-nxp-tx-context: a
# Teensy 4.1 dies ~20 s into its Ethernet uplink). On 2026-11-30 the documented
# re-apply command turned out to have been applying NONE of them (one patch was
# not a git diff, and `git apply` is all-or-nothing), so "remember to patch" is
# not a safeguard -- this is.
#
# A BUILD step, not a configure check, for the reason box_version_h is one: a
# tree updated after the last configure must still be caught.
#
# Each patch is checked with `git apply --reverse --check`: it succeeds only
# when every hunk is present exactly as the patch leaves it.
#
# EXTIO_ALLOW_UNPATCHED=1 in the environment downgrades the failure to a
# warning -- for deliberately trying a new Zephyr, never for an image you publish.

if(NOT PATCH_DIR OR NOT ZEPHYR_BASE)
  message(FATAL_ERROR "check_zephyr_patches: PATCH_DIR and ZEPHYR_BASE are required")
endif()

find_program(GIT git)
if(NOT GIT OR NOT EXISTS "${ZEPHYR_BASE}/.git")
  message(WARNING "Zephyr patches NOT checked: no git, or ${ZEPHYR_BASE} is not a git checkout")
  return()
endif()

file(GLOB patches "${PATCH_DIR}/*.patch")
list(SORT patches)
set(missing "")
foreach(p IN LISTS patches)
  execute_process(
    COMMAND ${GIT} apply --reverse --check "${p}"
    WORKING_DIRECTORY "${ZEPHYR_BASE}"
    RESULT_VARIABLE rc
    OUTPUT_QUIET ERROR_QUIET)
  if(NOT rc EQUAL 0)
    get_filename_component(n "${p}" NAME)
    list(APPEND missing "${n}")
  endif()
endforeach()

if(missing)
  list(JOIN missing "\n    " missing_txt)
  string(CONCAT msg "Zephyr tree ${ZEPHYR_BASE} is missing carried patches:\n    ${missing_txt}\n"
          "Reapply (see CHEATSHEET.md \"Patches\"):\n"
          "    cd ${ZEPHYR_BASE} && git apply ${PATCH_DIR}/*.patch\n"
          "A patch that will not apply has been taken upstream or needs rebasing; "
          "move it to patches/superseded/ or regenerate it with `git diff`.")
  if("$ENV{EXTIO_ALLOW_UNPATCHED}" STREQUAL "1")
    message(WARNING "${msg}\nEXTIO_ALLOW_UNPATCHED=1: building anyway. Do not publish this image.")
  else()
    message(FATAL_ERROR "${msg}\n(EXTIO_ALLOW_UNPATCHED=1 builds anyway, for experiments only.)")
  endif()
endif()

# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 Tencent. All rights reserved.
#
# Shared validation helpers for one-click installer/runtime scripts.
# Sourced by bash callers; die()/log() fallbacks are defined when absent.
# shellcheck shell=bash

if [[ "${ONE_CLICK_VALIDATION_LIB_LOADED:-0}" == "1" ]]; then
  return 0
fi
ONE_CLICK_VALIDATION_LIB_LOADED=1

if ! type die >/dev/null 2>&1; then
  die() {
    echo "[validation] ERROR: $*" >&2
    exit 1
  }
fi

if ! type log >/dev/null 2>&1; then
  log() {
    echo "[validation] $*" >&2
  }
fi

# Single source of truth for the pre-unification CUBE_EXTERNAL_* -> unified
# CUBE_SANDBOX_* mapping. Each entry is "old:new". Consumed by
# apply_deprecated_external_aliases (below) to migrate live env vars, and by the
# runtime-env strip loop in persist_unified_dep_config (lib/common.sh) to drop
# the legacy keys from disk. Keep this list as the only shell definition so both
# paths stay in lockstep when keys change.
ONE_CLICK_LEGACY_EXTERNAL_ALIAS_PAIRS=(
  "CUBE_EXTERNAL_MYSQL_HOST:CUBE_SANDBOX_MYSQL_HOST"
  "CUBE_EXTERNAL_MYSQL_PORT:CUBE_SANDBOX_MYSQL_PORT"
  "CUBE_EXTERNAL_MYSQL_USER:CUBE_SANDBOX_MYSQL_USER"
  "CUBE_EXTERNAL_MYSQL_PASSWORD:CUBE_SANDBOX_MYSQL_PASSWORD"
  "CUBE_EXTERNAL_MYSQL_DB:CUBE_SANDBOX_MYSQL_DB"
  "CUBE_EXTERNAL_REDIS_HOST:CUBE_SANDBOX_REDIS_HOST"
  "CUBE_EXTERNAL_REDIS_PORT:CUBE_SANDBOX_REDIS_PORT"
  "CUBE_EXTERNAL_REDIS_PASSWORD:CUBE_SANDBOX_REDIS_PASSWORD"
)

# Whether a host points at the local node. The bundled MySQL/Redis containers
# publish on the loopback address, so a loopback host is the *default* signal
# that cube should manage the bundled container. It is only a default, though:
# a user may run their own MySQL/Redis on 127.0.0.1 and ask cube not to start
# its container (see _dep_is_managed below).
#
# The whole IPv4 127.0.0.0/8 range is loopback, so any 127.x.y.z literal (with
# in-range octets) matches, not just 127.0.0.1. A zone/scope ID suffix
# (e.g. ::1%lo, 127.0.0.1%eth0) or a compressed IPv6 form other than ::1
# (e.g. 0:0::1) will NOT match and is treated as non-loopback. Deployments
# target IPv4, so that IPv6 gap is an accepted limitation rather than an
# oversight.
_host_is_loopback() {
  local host="${1:-}"
  case "${host}" in
    "" | localhost | ::1 | 0:0:0:0:0:0:0:1)
      return 0
      ;;
  esac
  # Any 127.0.0.0/8 literal is loopback. Match the dotted-quad shape, then
  # range-check the octets so e.g. 127.999.0.1 or a "127."-prefixed hostname
  # is not misclassified.
  if [[ "${host}" =~ ^127\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$ ]]; then
    local b="${BASH_REMATCH[1]}" c="${BASH_REMATCH[2]}" d="${BASH_REMATCH[3]}"
    (( 10#${b} <= 255 && 10#${c} <= 255 && 10#${d} <= 255 )) && return 0
  fi
  return 1
}

# Resolve whether cube manages the bundled container for a dependency -- a
# separate concern from where clients connect (*_HOST), so a user-run service on
# 127.0.0.1:<port> can be used without cube starting a conflicting container.
#   <unset>/auto    -> managed iff the host is loopback
#   1/true/yes/on   -> force managed (host must be loopback, else hard error)
#   0/false/no/off  -> force unmanaged (connect to an existing service)
# Call directly, NOT via $(...): die() inside a command substitution would only
# exit the subshell and the error would be swallowed.
_dep_is_managed() {
  local managed="$1" host="$2" name="$3"
  # ${managed,,} (lowercasing) requires bash 4+; safe under our glibc/distro
  # baseline, which ships bash 4+ everywhere the one-click installer runs.
  case "${managed,,}" in
    "" | auto)
      _host_is_loopback "${host}"
      return
      ;;
    1 | true | yes | on)
      if ! _host_is_loopback "${host}"; then
        die "${name}=1 (managed bundled container) is incompatible with a non-loopback host '${host}'; use a loopback host for the bundled container or set ${name}=0 to connect to an external service"
      fi
      return 0
      ;;
    0 | false | no | off)
      return 1
      ;;
    *)
      die "invalid ${name}: '${managed}' (expected auto, 1/true/yes/on, or 0/false/no/off)"
      ;;
  esac
}

mysql_is_managed() {
  _dep_is_managed "${CUBE_SANDBOX_MYSQL_MANAGED:-auto}" "${CUBE_SANDBOX_MYSQL_HOST:-127.0.0.1}" CUBE_SANDBOX_MYSQL_MANAGED
}

redis_is_managed() {
  _dep_is_managed "${CUBE_SANDBOX_REDIS_MANAGED:-auto}" "${CUBE_SANDBOX_REDIS_HOST:-127.0.0.1}" CUBE_SANDBOX_REDIS_MANAGED
}

# "External" means cube does not manage the local container, so the container /
# systemd unit / health checks must be skipped and clients use the configured
# host:port directly. It is the logical inverse of "managed".
mysql_is_external() {
  ! mysql_is_managed
}

redis_is_external() {
  ! redis_is_managed
}

# Authoritative migration shim for the pre-unification variable names. The
# external MySQL/Redis endpoint used to be configured through a separate
# CUBE_EXTERNAL_* set; it is now folded into the single CUBE_SANDBOX_* set,
# distinguished by HOST.
#
# CRITICAL: the legacy CUBE_EXTERNAL_* values are AUTHORITATIVE and OVERWRITE the
# corresponding CUBE_SANDBOX_* variable even when the latter is already set. On
# pre-unification installs the real external address/password lived only on
# CUBE_EXTERNAL_*, while CUBE_SANDBOX_* carried the bundled loopback defaults
# (127.0.0.1 / cube_pass / ceuhvu123). Mapping "only when the new var is unset"
# let that bundled default mask the real endpoint -- so an upgrade would silently
# rewrite DATABASE_URL / CUBE_PROXY_REDIS_* to point at 127.0.0.1 with the default
# password. Overwriting unconditionally (and clearing the legacy var afterwards)
# is the only safe migration: anyone who still has CUBE_EXTERNAL_* set intends it
# as their external endpoint. Safe to call repeatedly: the guard makes later
# calls no-ops.
apply_deprecated_external_aliases() {
  [[ "${ONE_CLICK_EXTERNAL_ALIASES_APPLIED:-0}" == "1" ]] && return 0
  ONE_CLICK_EXTERNAL_ALIASES_APPLIED=1

  local warned=0
  local _alias_mysql_host_mapped=0
  local _alias_redis_host_mapped=0
  local pair old new
  for pair in "${ONE_CLICK_LEGACY_EXTERNAL_ALIAS_PAIRS[@]}"; do
    old="${pair%%:*}"
    new="${pair##*:}"
    # Authoritatively map when the legacy var is set non-empty, overwriting any
    # existing new value, then clear the legacy var so it does not linger and
    # cannot re-trigger on a later resolution pass.
    if [[ -n "${!old:-}" ]]; then
      printf -v "${new}" '%s' "${!old}"
      export "${new?}"
      unset "${old}"
      warned=1
      case "${old}" in
        CUBE_EXTERNAL_MYSQL_HOST) _alias_mysql_host_mapped=1 ;;
        CUBE_EXTERNAL_REDIS_HOST) _alias_redis_host_mapped=1 ;;
      esac
    fi
  done

  # Preserve legacy semantics: under the old scheme any non-empty
  # CUBE_EXTERNAL_*_HOST meant "external", even 127.0.0.1. The new scheme treats
  # a loopback host as managed-by-default, so a legacy loopback external host
  # would otherwise flip to "bundled container". Force MANAGED=0 when a legacy
  # host was provided and the operator has not set MANAGED explicitly, so the
  # mapped config keeps behaving as external. The legacy HOST var was cleared
  # above, so key off the _alias_*_host_mapped flags set during the loop, which
  # record whether a legacy host was mapped.
  if [[ "${_alias_mysql_host_mapped}" == "1" && -z "${CUBE_SANDBOX_MYSQL_MANAGED:-}" ]]; then
    export CUBE_SANDBOX_MYSQL_MANAGED=0
    warned=1
  fi
  if [[ "${_alias_redis_host_mapped}" == "1" && -z "${CUBE_SANDBOX_REDIS_MANAGED:-}" ]]; then
    export CUBE_SANDBOX_REDIS_MANAGED=0
    warned=1
  fi

  if [[ "${warned}" == "1" ]]; then
    log "WARNING: CUBE_EXTERNAL_MYSQL_*/CUBE_EXTERNAL_REDIS_* are deprecated and were migrated onto CUBE_SANDBOX_MYSQL_*/CUBE_SANDBOX_REDIS_* (legacy values are authoritative and the old keys were cleared from the runtime env). Set CUBE_SANDBOX_*_HOST to a remote address, or *_MANAGED=0 to connect to a service on the local host, directly instead -- and delete the CUBE_EXTERNAL_* lines from your .env so the deprecated plaintext values do not linger there."
  fi
}

validate_ipv4_literal() {
  local value="$1"
  local name="${2:-IPv4 address}"
  local a b c d
  [[ "${value}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] \
    || die "invalid ${name}: ${value} (expected IPv4 address)"
  IFS=. read -r a b c d <<< "${value}"
  local octet
  for octet in "${a}" "${b}" "${c}" "${d}"; do
    [[ "${octet}" =~ ^[0-9]{1,3}$ ]] || die "invalid ${name}: ${value}"
    (( 10#${octet} >= 0 && 10#${octet} <= 255 )) \
      || die "invalid ${name}: ${value} (octet out of range)"
  done
}

validate_host_port() {
  local value="$1"
  local name="${2:-host:port}"
  local host port
  [[ -n "${value}" ]] || die "${name} must not be empty"
  # This value is written into env files and later into YAML/TOML snippets.
  # Keep it intentionally narrow: hostnames/IPv4 plus :port, no quotes,
  # whitespace, slash, comments, or control characters.
  [[ "${value}" =~ ^[A-Za-z0-9.-]+:[0-9]+$ ]] \
    || die "invalid ${name}: ${value} (expected host:port)"
  host="${value%:*}"
  port="${value##*:}"
  [[ -n "${host}" && -n "${port}" ]] || die "invalid ${name}: ${value}"
  (( 10#${port} >= 1 && 10#${port} <= 65535 )) \
    || die "invalid ${name}: ${value} (port out of range)"
}

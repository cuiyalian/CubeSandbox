#!/bin/bash
# CubeProxy container entrypoint.
#
# Layout:
#   - Foreground: openresty/nginx (PID 1's main duty after exec)
#   - Background: crond, log rotation

set -u

GLOBAL_CONF_PATH="${CUBE_PROXY_GLOBAL_CONF_PATH:-/usr/local/openresty/nginx/conf/global/global.conf}"
RESOLVER_INCLUDE_PATH="${CUBE_PROXY_RESOLVER_INCLUDE_PATH:-/usr/local/openresty/nginx/conf/includes/resolver.inc}"

die() {
  echo "$(date -Iseconds) FATAL: $*" >&2
  return 1
}

ipv4_literal_is_valid() {
  local value="${1:-}"
  local a b c d octet
  [[ "${value}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  IFS=. read -r a b c d <<< "${value}"
  for octet in "${a}" "${b}" "${c}" "${d}"; do
    [[ "${octet}" =~ ^[0-9]{1,3}$ ]] || return 1
    (( 10#${octet} >= 0 && 10#${octet} <= 255 )) || return 1
  done
  return 0
}

ipv6_literal_is_valid() {
  local value="${1:-}"
  [[ -n "${value}" ]] || return 1
  value="${value#\[}"
  value="${value%\]}"
  [[ "${value}" == *:* ]] || return 1
  [[ "${value}" =~ ^[0-9A-Fa-f:.]+$ ]] || return 1
  return 0
}

is_ip_literal() {
  local value="${1:-}"
  ipv4_literal_is_valid "${value}" || ipv6_literal_is_valid "${value}"
}

discover_resolver_nameservers() {
  local path="${1:-${CUBE_PROXY_RESOLV_CONF:-/etc/resolv.conf}}"
  [[ -f "${path}" ]] || return 0

  local line keyword nameserver
  declare -A seen_nameservers=()
  while IFS= read -r line || [[ -n "${line}" ]]; do
    read -r keyword nameserver _ <<< "${line}"
    [[ "${keyword:-}" == "nameserver" ]] || continue
    [[ -n "${nameserver}" ]] || continue
    ipv4_literal_is_valid "${nameserver}" || continue
    [[ -n "${seen_nameservers[${nameserver}]:-}" ]] && continue
    seen_nameservers["${nameserver}"]=1
    printf '%s\n' "${nameserver}"
  done < "${path}"
}

read_redis_host_from_global_conf() {
  local path="${1:-${GLOBAL_CONF_PATH}}"
  [[ -f "${path}" ]] || return 0

  local line
  while IFS= read -r line || [[ -n "${line}" ]]; do
    if [[ "${line}" =~ ^[[:space:]]*set[[:space:]]+\$redis_ip[[:space:]]+\"([^\"]*)\"[[:space:]]*\;[[:space:]]*$ ]]; then
      printf '%s\n' "${BASH_REMATCH[1]}"
      return 0
    fi
  done < "${path}"
}

resolve_redis_host() {
  if [[ -n "${CUBE_PROXY_REDIS_IP:-}" ]]; then
    printf '%s\n' "${CUBE_PROXY_REDIS_IP}"
    return 0
  fi

  local redis_host=""
  redis_host="$(read_redis_host_from_global_conf)"
  if [[ -n "${redis_host}" ]]; then
    printf '%s\n' "${redis_host}"
    return 0
  fi

  printf '%s\n' "127.0.0.1"
}

resolve_redis_host_source() {
  if [[ -n "${CUBE_PROXY_REDIS_IP:-}" ]]; then
    printf '%s\n' "CUBE_PROXY_REDIS_IP"
    return 0
  fi

  local redis_host=""
  redis_host="$(read_redis_host_from_global_conf)"
  if [[ -n "${redis_host}" ]]; then
    printf '%s\n' 'global.conf: $redis_ip'
    return 0
  fi

  printf '%s\n' "default redis host"
}

build_cube_proxy_resolver_include() {
  local resolver_list="${1:-}"
  if [[ -z "${resolver_list}" ]]; then
    printf '%s\n' "# no nginx resolver required"
    return 0
  fi

  printf 'resolver %s ipv6=off valid=30s;\nresolver_timeout 5s;\n' "${resolver_list}"
}

ensure_hostname_target_has_resolver() {
  local target="${1:-}"
  local resolver_list="${2:-}"
  local target_var="${3:-target}"

  if ! is_ip_literal "${target}" && [[ -z "${resolver_list}" ]]; then
    die "${target_var} '${target}' is not an IP literal, but no nginx resolver nameserver could be discovered from ${CUBE_PROXY_RESOLV_CONF:-/etc/resolv.conf}. IPv6-only resolvers are not currently supported. Ensure the container resolv.conf has at least one IPv4 nameserver."
  fi
}

render_resolver_include() {
  local resolver_list="${1:-}"
  local tmp="${RESOLVER_INCLUDE_PATH}.tmp"

  mkdir -p "$(dirname "${RESOLVER_INCLUDE_PATH}")"
  if ! build_cube_proxy_resolver_include "${resolver_list}" > "${tmp}"; then
    rm -f "${tmp}"
    die "failed to render resolver include: ${RESOLVER_INCLUDE_PATH}" || return 1
  fi
  mv -f "${tmp}" "${RESOLVER_INCLUDE_PATH}"
}

prepare_resolver_include() {
  local redis_host redis_host_source resolver_list
  redis_host="$(resolve_redis_host)"
  redis_host_source="$(resolve_redis_host_source)"
  resolver_list=""

  if ! is_ip_literal "${redis_host}"; then
    local -a discovered_nameservers=()
    mapfile -t discovered_nameservers < <(discover_resolver_nameservers)
    if [[ "${#discovered_nameservers[@]}" -gt 0 ]]; then
      resolver_list="${discovered_nameservers[*]}"
    fi
  fi

  ensure_hostname_target_has_resolver "${redis_host}" "${resolver_list}" "${redis_host_source}" || return 1
  render_resolver_include "${resolver_list}" || return 1
}

main() {
  prepare_resolver_include || exit 1

  /usr/sbin/crond
  exec /usr/local/openresty/nginx/sbin/nginx
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi

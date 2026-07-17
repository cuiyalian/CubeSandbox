-- file name: redis_iresty.lua
local redis_c = require "resty.redis"

local ok, new_tab = pcall(require, "table.new")
if not ok or type(new_tab) ~= "function" then
    new_tab = function(narr, nrec)
        return {}
    end
end

local _M = new_tab(0, 155)
_M.version = '0.01'

local commands = {"append", "auth", "bgrewriteaof", "bgsave", "bitcount", "bitop", "blpop", "brpop", "brpoplpush",
                  "client", "config", "dbsize", "debug", "decr", "decrby", "del", "discard", "dump", "echo", "eval",
                  "exec", "exists", "expire", "expireat", "flushall", "flushdb", "get", "getbit", "getrange", "getset",
                  "hdel", "hexists", "hget", "hgetall", "hincrby", "hincrbyfloat", "hkeys", "hlen", "hmget", "hmset",
                  "hscan", "hset", "hsetnx", "hvals", "incr", "incrby", "incrbyfloat", "info", "keys", "lastsave",
                  "lindex", "linsert", "llen", "lpop", "lpush", "lpushx", "lrange", "lrem", "lset", "ltrim", "mget",
                  "migrate", "monitor", "move", "mset", "msetnx", "multi", "object", "persist", "pexpire", "pexpireat",
                  "ping", "psetex", "psubscribe", "pttl", "publish", --[[ "punsubscribe", ]] "pubsub", "quit",
                  "randomkey", "rename", "renamenx", "restore", "rpop", "rpoplpush", "rpush", "rpushx", "sadd", "save",
                  "scan", "scard", "script", "sdiff", "sdiffstore", "select", "set", "setbit", "setex", "setnx",
                  "setrange", "shutdown", "sinter", "sinterstore", "sismember", "slaveof", "slowlog", "smembers",
                  "smove", "sort", "spop", "srandmember", "srem", "sscan", "strlen", --[[ "subscribe",  ]] "sunion",
                  "sunionstore", "sync", "time", "ttl", "type", --[[ "unsubscribe", ]] "unwatch", "watch", "zadd",
                  "zcard", "zcount", "zincrby", "zinterstore", "zrange", "zrangebyscore", "zrank", "zrem",
                  "zremrangebyrank", "zremrangebyscore", "zrevrange", "zrevrangebyscore", "zrevrank", "zscan", "zscore",
                  "zunionstore", "evalsha"}

local mt = {
    __index = _M
}

local function trim(s)
    return (s:gsub("^%s*(.-)%s*$", "%1"))
end

local function parse_sentinel_nodes(raw)
    local out = {}
    if not raw or raw == "" then
        return out
    end
    for part in string.gmatch(raw, "[^,]+") do
        part = trim(part)
        if part ~= "" then
            table.insert(out, part)
        end
    end
    return out
end

local function split_host_port(addr, default_port)
    local host, port = addr:match("^([^:]+):(%d+)$")
    if host then
        return host, tonumber(port)
    end
    return addr, default_port
end

-- Short TTL for the cached Sentinel master address. Kept small so a failover
-- is observed within seconds even if the stale master stays reachable.
local SENTINEL_MASTER_TTL = 15

local function sentinel_master_cache_key(self)
    return (self.redis_master_name or "") .. "@" .. (self.redis_sentinel_nodes or "")
end

local function get_cached_master(self)
    local dict = ngx.shared.redis_sentinel_master
    if not dict then
        return nil
    end
    local val = dict:get(sentinel_master_cache_key(self))
    if not val then
        return nil
    end
    local ip, port = val:match("^(.+):(%d+)$")
    if ip then
        return ip, tonumber(port)
    end
    return nil
end

local function set_cached_master(self, ip, port)
    local dict = ngx.shared.redis_sentinel_master
    if dict then
        dict:set(sentinel_master_cache_key(self), ip .. ":" .. port, SENTINEL_MASTER_TTL)
    end
end

local function clear_cached_master(self)
    local dict = ngx.shared.redis_sentinel_master
    if dict then
        dict:delete(sentinel_master_cache_key(self))
    end
end

-- 每次连接前通过 Sentinel 查询当前 master, 适配 failover.
local function resolve_master_via_sentinel(self)
    local sentinels = parse_sentinel_nodes(self.redis_sentinel_nodes)
    if #sentinels == 0 then
        return nil, nil, "redis_sentinel_nodes is empty"
    end

    -- Do not fall back to redis_pd: many deployments only set requirepass on
    -- the Redis master, while Sentinel has no AUTH configured.
    local sentinel_pd = self.redis_sentinel_pd

    local last_err
    for _, sentinel_addr in ipairs(sentinels) do
        local host, port = split_host_port(sentinel_addr, 26379)
        local redis = redis_c:new()
        redis:set_timeout(self.timeout)
        local ok, err = redis:connect(host, port)
        if ok then
            if sentinel_pd and sentinel_pd ~= "" then
                local auth_ok, auth_err = redis:auth(sentinel_pd)
                if not auth_ok then
                    redis:close()
                    last_err = auth_err
                    goto continue
                end
            end
            local res, qerr = redis:sentinel("get-master-addr-by-name", self.redis_master_name)
            redis:close()
            if res and type(res) == "table" and res[1] and res[2] then
                return res[1], tonumber(res[2])
            end
            last_err = qerr or "bad sentinel reply"
        else
            last_err = err
        end
        ::continue::
    end
    return nil, nil, last_err or "sentinel lookup failed"
end

local function is_redis_null(res)
    if type(res) == "table" then
        for k, v in pairs(res) do
            if v ~= ngx.null then
                return false
            end
        end
        return true
    elseif res == ngx.null then
        return true
    elseif res == nil then
        return true
    end

    return false
end

function _M.connect_mod(self, redis)
    redis:set_timeout(self.timeout)
    if self.redis_master_name and self.redis_master_name ~= "" then
        -- Fast path: reuse the cached master address to avoid a Sentinel probe
        -- on every command. On a failed connect (likely a failover) drop the
        -- cache entry and fall through to a fresh Sentinel lookup.
        local cip, cport = get_cached_master(self)
        if cip then
            local ok = redis:connect(cip, cport)
            if ok then
                return ok
            end
            clear_cached_master(self)
        end
        local ip, port, err = resolve_master_via_sentinel(self)
        if not ip then
            return nil, err
        end
        -- Cache only after connect succeeds so a transient failure does not
        -- leave a stale address that forces an extra failed connect cycle.
        local ok, cerr = redis:connect(ip, port)
        if not ok then
            return nil, cerr
        end
        set_cached_master(self, ip, port)
        return ok
    end
    return redis:connect(self.redis_ip, self.redis_port)
end

function _M.auth_mod(self, redis)
    return redis:auth(self.redis_pd)
end

function _M.select_mod(self, redis)
    return redis:select(self.redis_index)
end

function _M.set_keepalive_mod(redis)
    -- put it into the connection pool of size 100, with 60 seconds max idle time
    return redis:set_keepalive(60000, 1000)
end

function _M.init_pipeline(self)
    self._reqs = {}
end

function _M.commit_pipeline(self)
    local reqs = self._reqs

    if nil == reqs or 0 == #reqs then
        return {}, "no pipeline"
    else
        self._reqs = nil
    end

    local redis, err = redis_c:new()
    if not redis then
        return nil, err
    end

    local ok, err = self:connect_mod(redis)
    if not ok then
        return {}, err
    end

    redis:init_pipeline()
    for _, vals in ipairs(reqs) do
        local fun = redis[vals[1]]
        table.remove(vals, 1)

        fun(redis, unpack(vals))
    end

    local results, err = redis:commit_pipeline()
    if not results or err then
        return {}, err
    end

    if is_redis_null(results) then
        results = {}
        ngx.log(ngx.WARN, "is null")
    end
    -- table.remove (results , 1)

    self.set_keepalive_mod(redis)

    for i, value in ipairs(results) do
        if is_redis_null(value) then
            results[i] = nil
        end
    end

    return results, err
end

function _M.subscribe(self, channel)
    local redis, err = redis_c:new()
    if not redis then
        return nil, err
    end

    local ok, err = self:connect_mod(redis)
    if not ok or err then
        return nil, err
    end

    ok, err = self:auth_mod(redis)
    if not ok or err then
        return nil, err
    end

    ok, err = self:select_mod(redis)
    if not ok or err then
        return nil, err
    end

    local res, err = redis:subscribe(channel)
    if not res then
        return nil, err
    end

    res, err = redis:read_reply()
    if not res then
        return nil, err
    end

    redis:unsubscribe(channel)
    self.set_keepalive_mod(redis)

    return res, err
end

local function do_command(self, cmd, ...)
    if self._reqs then
        table.insert(self._reqs, {cmd, ...})
        return
    end

    local redis, err = redis_c:new()
    if not redis then
        return nil, err
    end

    local ok, err = self:connect_mod(redis)
    if not ok or err then
        return nil, err
    end

    ok, err = self:auth_mod(redis)
    if not ok or err then
        return nil, err
    end

    ok, err = self:select_mod(redis)
    if not ok or err then
        return nil, err
    end

    local fun = redis[cmd]
    local result, err = fun(redis, ...)
    if not result or err then
        -- ngx.log(ngx.ERR, "pipeline result:", result, " err:", err)
        return nil, err
    end

    if is_redis_null(result) then
        result = nil
    end

    self.set_keepalive_mod(redis)

    return result, err
end

for i = 1, #commands do
    local cmd = commands[i]
    _M[cmd] = function(self, ...)
        return do_command(self, cmd, ...)
    end
end

function _M.get_redis_address(self)
    if self.redis_master_name and self.redis_master_name ~= "" then
        return string.format("sentinel:%s(%s)", self.redis_master_name, self.redis_sentinel_nodes or "")
    end
    return string.format("%s:%d", self.redis_ip, self.redis_port)
end

function _M.new(self, opts)
    opts = opts or {}
    local timeout = (opts.timeout and opts.timeout * 1000) or 1000

    return setmetatable({
        timeout = timeout,
        redis_index = opts.redis_index or 0,
        redis_ip = opts.redis_ip or "",
        redis_port = opts.redis_port or 0,
        redis_pd = opts.redis_pd or "",
        redis_master_name = opts.redis_master_name or "",
        redis_sentinel_nodes = opts.redis_sentinel_nodes or "",
        redis_sentinel_pd = opts.redis_sentinel_pd or "",
        _reqs = nil
    }, mt)
end

return _M

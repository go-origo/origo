package redis

import goredis "github.com/redis/go-redis/v9"

// The keys of a store, after the start they share:
//
//	id               counts the jobs, and gives each its ID
//	job:<id>         hash of the job, until it succeeds or is deleted
//	waiting:<queue>  sorted set of the IDs that are due, by priority and then ID
//	delayed:<queue>  sorted set of the IDs that are not, by time
//	leased:<queue>   sorted set of the IDs that a worker holds, by the end of the lease
//	failed           sorted set of the IDs that failed, by time
//	failures         hash of how many of them each queue has
//	unique:<key>     ID of the job that holds the key
//	debounce:<key>   hash of the ID that waits with the key, and when the first one came
//	queues, paused   sets of queues
//
// Times are milliseconds on the clock of the server.
const functions = `
local base, clock = KEYS[1], redis.call('TIME')
local now = clock[1] * 1000 + math.floor(clock[2] / 1000)

-- enqueue makes a job wait until at. A score has room for IDs up to 2^50.
local function enqueue(id, queue, priority, at)
	if at > now then
		redis.call('ZADD', base .. 'delayed:' .. queue, at, id)
	else
		redis.call('ZADD', base .. 'waiting:' .. queue, priority * 2^50 + id, id)
	end
end

-- release gives the unique key of a job back, once untilAt has passed.
local function release(id, key, untilAt)
	key = base .. 'unique:' .. key
	if redis.call('GET', key) ~= id then return end
	if tonumber(untilAt) > now then
		redis.call('PEXPIREAT', key, untilAt)
	else
		redis.call('DEL', key)
	end
end

-- drop deletes a job.
local function drop(id)
	local job = redis.call('HMGET', base .. 'job:' .. id, 'queue', 'unique', 'debounce')
	if not job[1] then return end
	redis.call('ZREM', base .. 'waiting:' .. job[1], id)
	redis.call('ZREM', base .. 'delayed:' .. job[1], id)
	redis.call('ZREM', base .. 'leased:' .. job[1], id)
	if redis.call('ZREM', base .. 'failed', id) == 1 then
		redis.call('HINCRBY', base .. 'failures', job[1], -1)
	else
		release(id, job[2], 0)
		if job[3] ~= '' then redis.call('DEL', base .. 'debounce:' .. job[3]) end
	end
	redis.call('DEL', base .. 'job:' .. id)
end

-- store stores the jobs of the arguments from first, ten for each.
local function store(first)
	for i = first, #ARGV, 10 do
		local queue, at, unique, debounce, limit = ARGV[i + 1], tonumber(ARGV[i + 4]), ARGV[i + 6], ARGV[i + 8], tonumber(ARGV[i + 9])
		local id = string.format('%.0f', redis.call('INCR', base .. 'id'))
		if unique == '' or redis.call('SET', base .. 'unique:' .. unique, id, 'NX') then
			if debounce ~= '' then
				local key, since = base .. 'debounce:' .. debounce, now
				local old = redis.call('HMGET', key, 'id', 'since')
				if old[1] then
					drop(old[1])
					since = tonumber(old[2])
				end
				if limit > 0 then at = math.min(at, since + limit) end
				redis.call('HSET', key, 'id', id, 'since', since)
			end
			redis.call('HSET', base .. 'job:' .. id, 'job', ARGV[i], 'queue', queue, 'payload', ARGV[i + 2],
				'priority', ARGV[i + 3], 'attempt', 0, 'max', ARGV[i + 5], 'lease', 0,
				'unique', unique, 'until', ARGV[i + 7], 'debounce', debounce)
			redis.call('SADD', base .. 'queues', queue)
			enqueue(id, queue, ARGV[i + 3], at)
		end
	end
end
`

// held ends a script unless the job is still reserved as the worker knows it. A number for
// each reservation tells them apart: a snooze gives the attempt back.
const held = `
local queue, id = ARGV[1], ARGV[2]
if redis.call('HGET', base .. 'job:' .. id, 'lease') ~= ARGV[3] or not redis.call('ZSCORE', base .. 'leased:' .. queue, id) then
	return 0
end
`

func script(body string) *goredis.Script { return goredis.NewScript(functions + body) }

var push = script(`store(1)
return 1`)

// It moves a hundred delayed jobs that came due at a time, or as many as asked for, so that
// a large dispatch does not hold up the server.
var reserve = script(`
local queue, limit = ARGV[1], tonumber(ARGV[2])
redis.call('SADD', base .. 'queues', queue)
if redis.call('SISMEMBER', base .. 'paused', queue) == 1 then return {} end

local waiting, delayed, leased = base .. 'waiting:' .. queue, base .. 'delayed:' .. queue, base .. 'leased:' .. queue
for _, id in ipairs(redis.call('ZRANGEBYSCORE', delayed, '-inf', now, 'LIMIT', 0, math.max(100, limit))) do
	redis.call('ZREM', delayed, id)
	enqueue(id, queue, redis.call('HGET', base .. 'job:' .. id, 'priority') or 1, 0)
end
local ids = redis.call('ZRANGEBYSCORE', leased, '-inf', now, 'LIMIT', 0, limit)
if #ids < limit then
	for _, id in ipairs(redis.call('ZRANGE', waiting, 0, limit - #ids - 1)) do
		redis.call('ZREM', waiting, id)
		ids[#ids + 1] = id
	end
end

local jobs = {}
for _, id in ipairs(ids) do
	local key = base .. 'job:' .. id
	if redis.call('EXISTS', key) == 1 then
		redis.call('HINCRBY', key, 'attempt', 1)
		redis.call('HINCRBY', key, 'lease', 1)
		redis.call('ZADD', leased, now + ARGV[3], id)
		local job = redis.call('HMGET', key, 'job', 'payload', 'attempt', 'max', 'lease', 'debounce')
		if job[6] ~= '' then
			redis.call('DEL', base .. 'debounce:' .. job[6])
			redis.call('HSET', key, 'debounce', '')
		end
		jobs[#jobs + 1] = {id, job[1], job[2], job[3], job[4], job[5]}
	else -- evicted
		redis.call('ZREM', leased, id)
	end
end
return jobs`)

var renew = script(held + `
redis.call('ZADD', base .. 'leased:' .. queue, now + ARGV[4], id)
return 1`)

var settle = script(held + `
local outcome, at, key = ARGV[4], tonumber(ARGV[5]), base .. 'job:' .. id
local job = redis.call('HMGET', key, 'priority', 'unique', 'until')
redis.call('ZREM', base .. 'leased:' .. queue, id)
if outcome == 'snoozed' or outcome == 'retrying' then
	if outcome == 'snoozed' then redis.call('HINCRBY', key, 'attempt', -1) end
	enqueue(id, queue, job[1], at)
elseif outcome == 'failed' then
	redis.call('HSET', key, 'error', ARGV[6])
	redis.call('ZADD', base .. 'failed', now, id)
	redis.call('HINCRBY', base .. 'failures', queue, 1)
	release(id, job[2], 0)
else
	release(id, job[2], job[3])
	redis.call('DEL', key)
end
store(7)
return 1`)

var sizes = script(`
local out = {}
for _, queue in ipairs(redis.call('SMEMBERS', base .. 'queues')) do
	local delayed, leased = base .. 'delayed:' .. queue, base .. 'leased:' .. queue
	local due, lapsed = redis.call('ZCOUNT', delayed, '-inf', now), redis.call('ZCOUNT', leased, '-inf', now)
	out[#out + 1] = {
		queue,
		redis.call('ZCARD', base .. 'waiting:' .. queue) + due + lapsed,
		redis.call('ZCARD', delayed) - due,
		redis.call('ZCARD', leased) - lapsed,
		tonumber(redis.call('HGET', base .. 'failures', queue) or 0),
		redis.call('SISMEMBER', base .. 'paused', queue),
	}
end
return out`)

var clearQueue = script(`
local count = 0
for set, last in pairs({['waiting:'] = '+inf', ['delayed:'] = '+inf', ['leased:'] = now}) do
	for _, id in ipairs(redis.call('ZRANGEBYSCORE', base .. set .. ARGV[1], '-inf', last)) do
		drop(id)
		count = count + 1
	end
end
return count`)

var failed = script(`
local ids, out = redis.call('ZREVRANGE', base .. 'failed', 0, ARGV[1] - 1, 'WITHSCORES'), {}
for i = 1, #ids, 2 do
	local job = redis.call('HMGET', base .. 'job:' .. ids[i], 'job', 'queue', 'attempt', 'error')
	out[#out + 1] = {ids[i], ids[i + 1], job[1], job[2], job[3], job[4]}
end
return out`)

var retry = script(`
local ids, retried, skipped = {ARGV[1]}, 0, 0
if ARGV[1] == '0' then ids = redis.call('ZRANGE', base .. 'failed', 0, -1) end
for _, id in ipairs(ids) do
	if redis.call('ZSCORE', base .. 'failed', id) then
		local key = base .. 'job:' .. id
		local job = redis.call('HMGET', key, 'queue', 'priority', 'attempt', 'max', 'unique')
		if job[5] ~= '' and not redis.call('SET', base .. 'unique:' .. job[5], id, 'NX') then
			skipped = skipped + 1
		else
			redis.call('ZREM', base .. 'failed', id)
			redis.call('HINCRBY', base .. 'failures', job[1], -1)
			redis.call('HSET', key, 'max', math.max(job[4], job[3] + 1))
			enqueue(id, job[1], job[2], 0)
			retried = retried + 1
		end
	end
end
return {retried, skipped}`)

var forget = script(`
if not redis.call('ZSCORE', base .. 'failed', ARGV[1]) then return 0 end
drop(ARGV[1])
return 1`)

var flush = script(`
local ids = redis.call('ZRANGEBYSCORE', base .. 'failed', '-inf', now - ARGV[1])
for _, id in ipairs(ids) do drop(id) end
return #ids`)

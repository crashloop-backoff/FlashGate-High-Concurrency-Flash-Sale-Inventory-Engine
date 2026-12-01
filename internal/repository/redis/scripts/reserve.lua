-- KEYS[1]: idem:{event_id}:{key}
-- KEYS[2]: event:{event_id}:stock
-- ARGV[1]: quantity
-- ARGV[2]: idempotency TTL in seconds (2x RESERVATION_TTL)
-- ARGV[3]: idempotency marker value
-- Returns:
--   1  = reserved (stock decremented and idempotency key set)
--   0  = idempotency key already exists
--  -1  = insufficient stock
--  -2  = cache miss (stock key does not exist)

if redis.call("EXISTS", KEYS[1]) == 1 then
    return 0
end

local stock = redis.call("GET", KEYS[2])
if not stock then
    return -2
end

local qty = tonumber(ARGV[1])
if tonumber(stock) < qty then
    return -1
end

redis.call("DECRBY", KEYS[2], qty)
redis.call("SET", KEYS[1], ARGV[3], "EX", tonumber(ARGV[2]))
return 1

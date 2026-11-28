-- Three token buckets per org (RPM, input TPM, output TPM), checked and
-- updated atomically: a reservation debits all three or none.
-- Mirrors src/bucket.rs. KEYS = the three bucket keys.
-- ARGV = cap1, cap2, cap3, amount1, amount2, amount3, mode ("reserve" | "refund").
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local mode = ARGV[7]
local tokens, stamps = {}, {}
local wait = 0
for i = 1, 3 do
  local cap = tonumber(ARGV[i])
  local amount = tonumber(ARGV[i + 3])
  local b = redis.call('HMGET', KEYS[i], 'tokens', 'ts')
  local tok = tonumber(b[1]) or cap
  local ts = tonumber(b[2]) or now
  if now > ts then tok = math.min(cap, tok + (now - ts) * cap / 60000) else now = math.max(now, ts) end
  tokens[i] = tok
  if mode == 'reserve' and amount > tok then
    if amount > cap then
      wait = math.max(wait, 60000)
    else
      wait = math.max(wait, math.ceil((amount - tok) * 60000 / cap))
    end
  end
end
if wait > 0 then return {0, wait} end
for i = 1, 3 do
  local cap = tonumber(ARGV[i])
  local amount = tonumber(ARGV[i + 3])
  local tok
  if mode == 'reserve' then tok = tokens[i] - amount else tok = math.min(cap, tokens[i] + amount) end
  redis.call('HSET', KEYS[i], 'tokens', tostring(tok), 'ts', tostring(now))
  redis.call('PEXPIRE', KEYS[i], 120000)
end
return {1, 0}

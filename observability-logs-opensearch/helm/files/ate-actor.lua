-- Labels worker pod lines with their owner, read only from the label group Agent Substrate writes.

-- Prefixes from ateor-controller's owners file and the label each stands for.
local OWNERS = {
    ["comp"] = "openchoreo.dev/component-uid",
    ["res"] = "openchoreo.dev/resource-uid",
}
local TEMPLATE = "^(%l[%l%d]*)%-(%x%x%x%x%x%x%x%x%-%x%x%x%x%-%x%x%x%x%-%x%x%x%x%-%x%x%x%x%x%x%x%x%x%x%x%x)%-r%-%x+$"
local COPIED = { "ate.actor.name", "ate.template.name", "ate.actor.container.name" }
local ENVELOPE = {
    ["time"] = true, ["message"] = true, ["labels"] = true, ["logging.googleapis.com/labels"] = true,
    ["trace_id"] = true, ["span_id"] = true, ["trace_flags"] = true,
    ["log.iostream"] = true, ["ate.log.partial"] = true,
}

function ate_actor(tag, timestamp, record)
    local line = record["ate"]
    record["ate"] = nil
    local kubernetes = record["kubernetes"]
    if type(line) ~= "table" or type(kubernetes) ~= "table" then
        return 2, timestamp, record
    end
    local group = line["labels"]
    if type(group) ~= "table" then
        group = line["logging.googleapis.com/labels"]
    end
    if type(group) ~= "table" or type(group["ate.template.name"]) ~= "string" then
        return 2, timestamp, record
    end

    if type(kubernetes["labels"]) ~= "table" then
        kubernetes["labels"] = {}
    end
    local labels = kubernetes["labels"]
    local prefix, owner = string.match(group["ate.template.name"], TEMPLATE)
    -- The sandbox runtime's own lines stay out of the owner's logs.
    if prefix and OWNERS[prefix] and group["ate.actor.container.name"] ~= "_sandbox" then
        labels[OWNERS[prefix]] = string.lower(owner)
    end
    for _, key in ipairs(COPIED) do
        if type(group[key]) == "string" and group[key] ~= "" then
            labels[key] = group[key]
        end
    end
    -- A worker pod holds many sessions, so the session stands in for the container.
    if labels["ate.actor.name"] then
        kubernetes["container_name"] = labels["ate.actor.name"]
    end

    -- A line that was not JSON is carried as the message.
    if type(line["message"]) == "string" then
        local plain = true
        for key in pairs(line) do
            if not ENVELOPE[key] then
                plain = false
                break
            end
        end
        if plain then
            record["log"] = line["message"]
        end
    end
    return 2, timestamp, record
end

// What the agent's status file means for someone at the machine. No GNOME
// imports here, so that the tests run without a desktop.

const MAX_AGE = 15; // seconds; the agent writes about once per second

const UNKNOWN = {text: 'Builds: unknown', icon: 'dialog-question-symbolic'};

function parse(text, now) {
    try {
        const status = JSON.parse(text);
        const fresh = Math.abs(now - status.time) <= MAX_AGE;
        return fresh && Array.isArray(status.slots) && status.slots.length ? status : null;
    } catch {
        return null;
    }
}

// describe returns the text and the icon to show. text is the content of the
// file or null, now is in unix seconds. Anything unclear is unknown, never free.
export function describe(text, now) {
    const status = parse(text, now);
    if (!status)
        return UNKNOWN;
    const busy = status.slots.filter(slot => slot?.state === 'busy');
    if (busy.length) {
        const since = Math.min(...busy.map(slot => Number.isFinite(slot.since) ? slot.since : now));
        const minutes = Math.floor((now - since) / 60);
        const time = minutes > 0 ? ` · ${minutes} min` : '';
        return status.accepting === false
            ? {text: `Finishing a build${time}`, icon: 'content-loading-symbolic'}
            : {text: `Building${time}`, icon: 'applications-engineering-symbolic'};
    }
    if (!status.slots.every(slot => slot?.state === 'free'))
        return UNKNOWN;
    switch (status.accepting) {
    case true:
        return {text: 'Idle, builds may start', icon: 'media-playback-pause-symbolic'};
    case false:
        return {text: 'Free', icon: 'object-select-symbolic'};
    default:
        return UNKNOWN;
    }
}

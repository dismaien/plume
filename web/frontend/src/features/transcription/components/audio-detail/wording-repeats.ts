// A disagreement about repetition is worth listening to first. Never use a
// string match to change speech, since real replies can repeat verbatim.
function words(text: string) {
    return text.toLowerCase().replace(/['’]/gu, '').match(/[\p{L}\p{N}]+/gu) ?? [];
}

export function possibleRepeat(original: string, alternative: string): boolean {
    const first = words(original);
    const second = words(alternative);
    for (let width = 1; width <= Math.min(32, first.length / 2); width++) {
        const copies = width === 1 ? 8 : width < 5 ? 4 : 2;
        let streak = 0;
        for (let i = width; i < first.length; i++) {
            streak = first[i] === first[i - width] ? streak + 1 : 0;
            if (streak < (copies - 1) * width) continue;
            const run = first.slice(i + 1 - width - streak, i + 1);
            const repeated = second.some((_, start) =>
                run.every((word, offset) => second[start + offset] === word));
            if (!repeated) return true;
        }
    }
    return false;
}

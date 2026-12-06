import test from 'node:test';
import assert from 'node:assert/strict';
import { possibleRepeat } from '../src/features/transcription/components/audio-detail/wording-repeats.ts';

test('flags a repeated sentence despite punctuation changes', () => {
    assert.equal(possibleRepeat("I'm in better shape today. I’m in better shape today!", "I'm in better shape today."), true);
});
test('flags loops within a turn even when some emphasis was real', () => {
    assert.equal(possibleRepeat('really, '.repeat(108), 'really, really, beyond what I can take'), true);
    assert.equal(possibleRepeat("I don’t know. ".repeat(7), 'I don’t know about Texas.'), true);
});
test('leaves brief replies and corroborated repetitions alone', () => {
    assert.equal(possibleRepeat('Yeah, yeah, yeah.', 'Yeah.'), false);
    assert.equal(possibleRepeat('Ergebnisoffen. '.repeat(4), 'Ergebnisoffen?'), false);
    const line = 'Kannst du mir morgen mehr sagen? ';
    assert.equal(possibleRepeat(line.repeat(2), line.repeat(2)), false);
});

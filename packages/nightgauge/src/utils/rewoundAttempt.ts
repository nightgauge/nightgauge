/** The fields of a Go run snapshot that say which attempt is current. */
interface AttemptSnapshot {
  stage?: string;
  stageStart?: string;
  supersededStages?: Array<{ stage: string; startedAt?: string }>;
}

/**
 * True when Go's current stage is an attempt a rewind already un-booked: until
 * the target stage begins, `stage` still names the origin, which has ended. A
 * re-dispatched stage has a new `stageStart`, so it does not match (#2844).
 */
export function currentAttemptWasRewound(goState: AttemptSnapshot): boolean {
  return (goState.supersededStages ?? []).some(
    (s) => s.stage === goState.stage && !!s.startedAt && s.startedAt === goState.stageStart
  );
}

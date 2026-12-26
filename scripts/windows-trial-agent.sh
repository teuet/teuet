#!/bin/sh
# A scripted worker and reviewer for the trial's fixed, tiny item.
set -eu
brief=$(cat)
case "$TEUET_RUN_ROLE" in
    worker)
        case "$brief" in
            *WINDOWS_TRIAL_INTERRUPT*)
                printf 'Trial worker waiting for cancellation\n'
                sleep "${TEUET_TRIAL_SLEEP:-600}"
                exit 1
                ;;
        esac
        printf 'Windows trial\n' > trial.txt
        git add trial.txt
        git -c user.name="Trial Worker" -c user.email=trial@example.invalid commit -qm "Write trial file"
        ;;
    reviewer)
        grep -HnFx 'Windows trial' trial.txt
        printf 'Review-Disposition: approve\n'
        ;;
esac

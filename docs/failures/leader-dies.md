# The IRO leader dies mid-reconfig

The leader dies while a reconfig runs. The new leader finishes it from the status record.

- **IRO sees:** a reconfig in the status, with or without saved acceptances
- **IRO does:** watches `Progress`; sends the same reconfig again only if no acceptance was saved and nothing reached the engine
- **Ends with:** the recovery finishes, never sent twice
- **Rules:** [reconfigs](../components/controller.md#repairing-a-fault), [taking over](../components/controller.md#taking-over)

[example leader-change]: ../scenarios/leader-change.json

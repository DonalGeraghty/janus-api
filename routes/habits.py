"""Habit tracking endpoints."""

from datetime import timedelta
from functools import wraps
from flask import Blueprint, jsonify, request
from pydantic import ValidationError
from core.habit_service import (HabitInput, HabitUpdate, HabitCheckinInput,
                               HabitLabelInput, HabitLabelUpdate, HabitSettingsInput, habit_today)
from services.firebase.habits import (HabitError, read_habits, create_habit, update_habit,
                                     delete_habit, list_checkins, save_checkin, save_settings, manage_label)
from core.request_auth import authenticated_identity


blueprint = Blueprint('aether_habits', __name__)

def protected(function):
    @wraps(function)
    def endpoint(*args, **kwargs):
        identity = authenticated_identity()
        if not identity:
            return jsonify(status='error', error='Unauthorized'), 401
        try:
            return function(identity, *args, **kwargs)
        except ValidationError:
            return jsonify(status='error', error='Invalid habit data', message='Check the name, schedule, colour, and other fields.'), 400
        except HabitError as error:
            return jsonify(status='error', error=str(error)), error.status
    return endpoint

def payload(model, partial=False):
    return model.model_validate(request.get_json(silent=True) or {}).model_dump(mode='json', exclude_unset=partial)

@blueprint.get('/api/habits')
@protected
def habits_list(identity):
    return jsonify(status='success', **read_habits(identity['email'], identity['account_id']))

@blueprint.post('/api/habits')
@protected
def habits_create(identity):
    return jsonify(status='success', **create_habit(identity['email'], identity['account_id'], payload(HabitInput))), 201

@blueprint.put('/api/habits/<habit_id>')
@protected
def habits_update(identity, habit_id):
    return jsonify(status='success', **update_habit(identity['email'], identity['account_id'], habit_id, payload(HabitUpdate, True)))

@blueprint.delete('/api/habits/<habit_id>')
@protected
def habits_delete(identity, habit_id):
    return jsonify(status='success', **delete_habit(identity['email'], identity['account_id'], habit_id))

@blueprint.put('/api/habits/settings')
@protected
def habits_settings(identity):
    return jsonify(status='success', **save_settings(identity['email'], identity['account_id'], payload(HabitSettingsInput)))

@blueprint.get('/api/habit-checkins')
@protected
def checkins_list(identity):
    # Defaults do not depend on the account's timezone; explicit calendar ranges should be supplied.
    today = habit_today()
    start = request.args.get('start', (today - timedelta(days=31)).isoformat())
    end = request.args.get('end', today.isoformat())
    return jsonify(status='success', checkins=list_checkins(identity['email'], identity['account_id'], start, end))

@blueprint.put('/api/habits/<habit_id>/checkins/<day>')
@protected
def checkins_save(identity, habit_id, day):
    return jsonify(status='success', **save_checkin(identity['email'], identity['account_id'], habit_id, day, payload(HabitCheckinInput)))

@blueprint.route('/api/habit-<kind>', methods=['POST'])
@blueprint.route('/api/habit-<kind>/<item_id>', methods=['PUT', 'DELETE'])
@protected
def labels_manage(identity, kind, item_id=None):
    if kind not in ('categories', 'groups'):
        raise HabitError('Not found', 404)
    data = None if request.method == 'DELETE' else payload(HabitLabelInput if request.method == 'POST' else HabitLabelUpdate, request.method == 'PUT')
    return jsonify(status='success', **manage_label(identity['email'], identity['account_id'], kind, request.method, data, item_id)), 201 if request.method == 'POST' else 200

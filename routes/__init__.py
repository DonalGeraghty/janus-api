"""Register feature blueprints without importing the application entry point."""


def register_routes(app):
    from . import ai_settings, auth, external_llm_nutrition, finance, habits, health, nutrition, push

    for feature in (auth, ai_settings, nutrition, external_llm_nutrition, push, habits, health, finance):
        app.register_blueprint(feature.blueprint)
